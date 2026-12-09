package packages

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

type mavenPOM struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
	Packaging  string `xml:"packaging"`
	Parent     struct {
		GroupID string `xml:"groupId"`
		Version string `xml:"version"`
	} `xml:"parent"`
}

type mavenMetadata struct {
	XMLName    xml.Name `xml:"metadata"`
	GroupID    string   `xml:"groupId"`
	ArtifactID string   `xml:"artifactId"`
	Versioning struct {
		Latest   string `xml:"latest,omitempty"`
		Release  string `xml:"release,omitempty"`
		Versions struct {
			Values []string `xml:"version"`
		} `xml:"versions"`
		LastUpdated string `xml:"lastUpdated"`
	} `xml:"versioning"`
}

var mavenPartPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
var mavenTimestampPattern = regexp.MustCompile(`-\d{8}\.\d{6}-\d+$`)

func mavenPath(group, artifact string) string {
	return strings.ReplaceAll(group, ".", "/") + "/" + artifact
}

func (m *migrator) findPOM(ctx context.Context, entry inventoryEntry, version string) (mavenPOM, []byte, error) {
	// REST supplies groupId.artifactId, which is ambiguous when artifactId
	// contains dots. Probe candidate POMs and verify their actual coordinates.
	name := entry.pkg.Name
	for index := strings.LastIndex(name, "."); index > 0; index = strings.LastIndex(name[:index], ".") {
		group, artifact := name[:index], name[index+1:]
		if !mavenPartPattern.MatchString(group) || !mavenPartPattern.MatchString(artifact) || !safeSegment(artifact) {
			continue
		}
		raw := entry.source + "/" + mavenPath(group, artifact) + "/" + url.PathEscape(version) + "/" + artifact + "-" + url.PathEscape(version) + ".pom"
		data, status, err := m.download(ctx, raw, entry, "basic")
		if err != nil {
			return mavenPOM{}, nil, err
		}
		if status == http.StatusNotFound {
			continue
		}
		if status != http.StatusOK {
			return mavenPOM{}, nil, fmt.Errorf("Maven POM returned HTTP %d", status)
		}
		if len(data) > maxJSON {
			return mavenPOM{}, nil, errors.New("Maven POM exceeds size limit")
		}
		var pom mavenPOM
		if xml.Unmarshal(data, &pom) != nil {
			return mavenPOM{}, nil, errors.New("invalid Maven POM")
		}
		if pom.GroupID == "" {
			pom.GroupID = pom.Parent.GroupID
		}
		if pom.Version == "" {
			pom.Version = pom.Parent.Version
		}
		if pom.GroupID != group || pom.ArtifactID != artifact || pom.Version != version {
			return mavenPOM{}, nil, errors.New("Maven POM coordinates differ from inventory; property-based coordinates are unsupported")
		}
		return pom, data, nil
	}
	return mavenPOM{}, nil, errors.New("could not resolve Maven groupId/artifactId from the REST package name and repository URL")
}

func (m *migrator) mavenMetadata(ctx context.Context, base, group, artifact string, ep Endpoint) (mavenMetadata, error) {
	ep.RegistryURL = base
	data, status, err := m.get(ctx, base+"/"+mavenPath(group, artifact)+"/maven-metadata.xml", ep, "basic", maxJSON)
	if err != nil {
		return mavenMetadata{}, err
	}
	var result mavenMetadata
	if status == http.StatusNotFound {
		result.GroupID, result.ArtifactID = group, artifact
		return result, nil
	}
	if status != http.StatusOK {
		return result, fmt.Errorf("Maven metadata returned HTTP %d", status)
	}
	if xml.Unmarshal(data, &result) != nil || result.GroupID != group || result.ArtifactID != artifact {
		return result, errors.New("invalid Maven artifact metadata")
	}
	return result, nil
}

func (m *migrator) prepareMaven(ctx context.Context, entry inventoryEntry) ([]operation, error) {
	if !mavenPartPattern.MatchString(entry.pkg.Name) || strings.Contains(entry.pkg.Name, "..") {
		return nil, errors.New("invalid Maven package coordinates")
	}
	var ops []operation
	var group, artifact string
	for _, version := range entry.versions {
		if !mavenPartPattern.MatchString(version.Name) || !safeSegment(version.Name) {
			return nil, errors.New("invalid Maven version")
		}
		if strings.Contains(strings.ToUpper(version.Name), "SNAPSHOT") || mavenTimestampPattern.MatchString(version.Name) {
			return nil, errors.New("Maven snapshots are unsupported; only immutable release versions can be migrated")
		}
		pom, data, err := m.findPOM(ctx, entry, version.Name)
		if err != nil {
			return nil, err
		}
		if group != "" && (group != pom.GroupID || artifact != pom.ArtifactID) {
			return nil, errors.New("Maven coordinates differ between package versions")
		}
		group, artifact = pom.GroupID, pom.ArtifactID
		extension := map[string]string{
			"": "jar", "jar": "jar", "maven-plugin": "jar", "bundle": "jar",
			"pom": "pom", "war": "war", "ear": "ear", "aar": "aar", "zip": "zip",
		}[pom.Packaging]
		if extension == "" {
			return nil, fmt.Errorf("unsupported Maven packaging %q", pom.Packaging)
		}
		prefix := "/" + mavenPath(group, artifact) + "/" + url.PathEscape(version.Name) + "/" + artifact + "-" + url.PathEscape(version.Name)
		uploads, err := m.mavenUploads(entry.target, prefix+".pom", data)
		if err != nil {
			return nil, err
		}
		ops = append(ops, uploads...)
		var suffixes []string
		if extension != "pom" {
			suffixes = []string{"." + extension, "-sources.jar", "-javadoc.jar"}
		}
		for i, suffix := range suffixes {
			data, status, err := m.download(ctx, entry.source+prefix+suffix, entry, "basic")
			if err != nil {
				return nil, err
			}
			if status == http.StatusNotFound && i != 0 {
				continue
			}
			if status != http.StatusOK {
				return nil, fmt.Errorf("Maven artifact %q returned HTTP %d", suffix, status)
			}
			if _, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err != nil {
				return nil, fmt.Errorf("Maven artifact %q is not a valid ZIP-based archive", suffix)
			}
			uploads, err := m.mavenUploads(entry.target, prefix+suffix, data)
			if err != nil {
				return nil, err
			}
			ops = append(ops, uploads...)
		}
	}
	if group == "" {
		return ops, nil
	}
	source, err := m.mavenMetadata(ctx, entry.source, group, artifact, m.cfg.Source)
	if err != nil {
		return nil, err
	}
	target, err := m.mavenMetadata(ctx, entry.target, group, artifact, m.cfg.Target)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, version := range target.Versioning.Versions.Values {
		set[version] = true
	}
	for _, version := range entry.versions {
		set[version.Name] = true
	}
	target.Versioning.Versions.Values = nil
	for version := range set {
		target.Versioning.Versions.Values = append(target.Versioning.Versions.Values, version)
	}
	sort.Strings(target.Versioning.Versions.Values)
	if target.Versioning.Latest == "" && set[source.Versioning.Latest] {
		target.Versioning.Latest = source.Versioning.Latest
	}
	if target.Versioning.Release == "" && set[source.Versioning.Release] {
		target.Versioning.Release = source.Versioning.Release
	}
	target.Versioning.LastUpdated = time.Now().UTC().Format("20060102150405")
	data, err := xml.Marshal(target)
	if err != nil {
		return nil, errors.New("encode Maven metadata")
	}
	uploads, err := m.mavenUploads(entry.target, "/"+mavenPath(group, artifact)+"/maven-metadata.xml", append([]byte(xml.Header), data...))
	if err != nil {
		return nil, err
	}
	return append(ops, uploads...), nil
}

func (m *migrator) mavenUploads(base, artifactPath string, data []byte) ([]operation, error) {
	sha1Sum, sha256Sum, md5Sum := sha1.Sum(data), sha256.Sum256(data), md5.Sum(data)
	files := []struct {
		suffix string
		data   []byte
	}{
		{"", data},
		{".sha1", []byte(hex.EncodeToString(sha1Sum[:]))},
		{".sha256", []byte(hex.EncodeToString(sha256Sum[:]))},
		{".md5", []byte(hex.EncodeToString(md5Sum[:]))},
	}
	var ops []operation
	for _, artifact := range files {
		file, err := m.stage(artifact.data)
		if err != nil {
			return nil, err
		}
		op := m.upload(http.MethodPut, base+artifactPath+artifact.suffix, file, "application/octet-stream", "basic", nil)
		op.description = fmt.Sprintf("publish Maven %q", artifactPath+artifact.suffix)
		ops = append(ops, op)
	}
	return ops, nil
}
