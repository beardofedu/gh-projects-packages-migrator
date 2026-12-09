package packages

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var gemNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

type gemVersion struct {
	Number   string `json:"number"`
	Platform string `json:"platform"`
	SHA      string `json:"sha"`
}

func (m *migrator) prepareGems(ctx context.Context, entry inventoryEntry) ([]operation, error) {
	if !gemNamePattern.MatchString(entry.pkg.Name) || !safeSegment(entry.pkg.Name) {
		return nil, errors.New("invalid RubyGems package name")
	}
	versions, err := m.gemVersions(ctx, entry)
	if err != nil {
		return nil, err
	}
	var ops []operation
	seen := map[string]bool{}
	for _, version := range entry.versions {
		if !safeSegment(version.Name) {
			return nil, errors.New("invalid RubyGems version")
		}
		found := false
		for _, meta := range versions {
			// A REST version can represent several native platform builds.
			if meta.Number != version.Name {
				continue
			}
			found = true
			suffix := ""
			if meta.Platform != "" && meta.Platform != "ruby" {
				if !safeSegment(meta.Platform) {
					return nil, errors.New("invalid RubyGems platform")
				}
				suffix = "-" + meta.Platform
			}
			filename := entry.pkg.Name + "-" + version.Name + suffix + ".gem"
			if seen[filename] {
				continue
			}
			seen[filename] = true
			data, status, err := m.download(ctx, entry.source+"/gems/"+url.PathEscape(filename), entry, "basic")
			if err != nil {
				return nil, err
			}
			if status != http.StatusOK {
				return nil, fmt.Errorf("RubyGems download returned HTTP %d", status)
			}
			if meta.SHA != "" {
				sum := sha256.Sum256(data)
				if !strings.EqualFold(meta.SHA, hex.EncodeToString(sum[:])) {
					return nil, errors.New("RubyGems package SHA-256 mismatch")
				}
			}
			if err := validateGem(data); err != nil {
				return nil, err
			}
			file, err := m.stage(data)
			if err != nil {
				return nil, err
			}
			op := m.upload(http.MethodPost, entry.target+"/api/v1/gems", file, "application/octet-stream", "bearer", nil)
			op.description = fmt.Sprintf("publish RubyGems %q version %q", filename, version.Name)
			ops = append(ops, op)
		}
		if !found {
			return nil, fmt.Errorf("RubyGems metadata missing inventory version %q", version.Name)
		}
	}
	return ops, nil
}

func (m *migrator) gemVersions(ctx context.Context, entry inventoryEntry) ([]gemVersion, error) {
	ep := m.cfg.Source
	ep.RegistryURL = entry.source
	compactURL := entry.source + "/info/" + url.PathEscape(entry.pkg.Name)
	data, compactStatus, err := m.get(ctx, compactURL, ep, "basic", maxJSON)
	if err != nil {
		return nil, err
	}
	if compactStatus == http.StatusOK {
		return parseGemCompactInfo(data)
	}
	if compactStatus != http.StatusNotFound && compactStatus != http.StatusMethodNotAllowed && compactStatus != http.StatusNotImplemented {
		return nil, fmt.Errorf("RubyGems compact index returned HTTP %d", compactStatus)
	}
	// The RubyGems.org JSON API is optional, not part of the documented
	// GitHub registry contract. Prefer Bundler's compact-index protocol.
	data, status, err := m.get(ctx, entry.source+"/api/v1/versions/"+url.PathEscape(entry.pkg.Name)+".json", ep, "basic", maxJSON)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("RubyGems discovery requires a compact index or versions JSON API (compact HTTP %d; JSON HTTP %d)", compactStatus, status)
	}
	var versions []gemVersion
	if json.Unmarshal(data, &versions) != nil {
		return nil, errors.New("invalid RubyGems versions metadata")
	}
	return versions, nil
}

func parseGemCompactInfo(data []byte) ([]gemVersion, error) {
	headerEnded := false
	var versions []gemVersion
	positions := map[string]int{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if !headerEnded {
			if line == "---" {
				headerEnded = true
			}
			continue
		}
		if line == "" {
			continue
		}
		versionPlatform, dependencies, ok := strings.Cut(line, " ")
		if !ok {
			return nil, errors.New("invalid RubyGems compact-index version row")
		}
		_, requirements, ok := strings.Cut(dependencies, "|")
		if !ok {
			return nil, errors.New("invalid RubyGems compact-index requirements")
		}
		number, platform, hasPlatform := strings.Cut(versionPlatform, "-")
		if !hasPlatform {
			platform = "ruby"
		}
		if !safeSegment(number) || !safeSegment(platform) || strings.ContainsAny(number+platform, " \t") {
			return nil, errors.New("invalid RubyGems compact-index version or platform")
		}
		meta := gemVersion{Number: number, Platform: platform}
		for _, requirement := range strings.Split(requirements, ",") {
			key, value, ok := strings.Cut(requirement, ":")
			if !ok || key != "checksum" {
				continue
			}
			digest, err := hex.DecodeString(value)
			if err != nil || len(digest) != sha256.Size {
				return nil, errors.New("invalid RubyGems compact-index SHA-256 checksum")
			}
			meta.SHA = value
		}
		key := number + "\x00" + platform
		if index, exists := positions[key]; exists {
			versions[index] = meta
		} else {
			positions[key] = len(versions)
			versions = append(versions, meta)
		}
	}
	if !headerEnded {
		return nil, errors.New("invalid RubyGems compact index: missing header separator")
	}
	return versions, nil
}

func validateGem(data []byte) error {
	reader := tar.NewReader(bytes.NewReader(data))
	files := map[string]bool{}
	for count := 0; ; count++ {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil || count > 10000 {
			return errors.New("invalid RubyGems package tar")
		}
		if header.Name == "metadata.gz" || header.Name == "data.tar.gz" {
			if files[header.Name] || header.Typeflag != tar.TypeReg {
				return errors.New("invalid RubyGems package members")
			}
			files[header.Name] = true
		}
	}
	if !files["metadata.gz"] || !files["data.tar.gz"] {
		return errors.New("RubyGems archive is missing metadata.gz or data.tar.gz")
	}
	return nil
}
