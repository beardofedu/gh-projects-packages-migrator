package packages

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
)

func npmNames(pkg string, sourceOwner, targetOwner string) (string, string, error) {
	leaf := pkg
	if strings.HasPrefix(pkg, "@") {
		parts := strings.Split(pkg, "/")
		if len(parts) != 2 || !strings.EqualFold(parts[0], "@"+sourceOwner) {
			return "", "", errors.New("npm package scope does not match the source owner")
		}
		leaf = parts[1]
	}
	if !safeSegment(leaf) || strings.ContainsAny(leaf, "@% ") || leaf != strings.ToLower(leaf) {
		return "", "", errors.New("invalid npm package name")
	}
	return "@" + strings.ToLower(sourceOwner) + "/" + leaf, "@" + strings.ToLower(targetOwner) + "/" + leaf, nil
}

func (m *migrator) prepareNPM(ctx context.Context, entry inventoryEntry) ([]operation, error) {
	sourceName, targetName, err := npmNames(entry.pkg.Name, m.cfg.Source.Owner, m.cfg.Target.Owner)
	if err != nil {
		return nil, err
	}
	data, status, err := m.download(ctx, entry.source+"/"+url.PathEscape(sourceName), entry, "bearer")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("npm metadata returned HTTP %d", status)
	}
	var packument struct {
		Versions map[string]struct {
			Dist struct {
				Tarball   string `json:"tarball"`
				Shasum    string `json:"shasum"`
				Integrity string `json:"integrity"`
			} `json:"dist"`
		} `json:"versions"`
		DistTags map[string]string `json:"dist-tags"`
	}
	if err := json.Unmarshal(data, &packument); err != nil {
		return nil, errors.New("invalid npm metadata")
	}
	var ops []operation
	for _, version := range entry.versions {
		if !safeSegment(version.Name) {
			return nil, errors.New("invalid npm version")
		}
		meta, ok := packument.Versions[version.Name]
		if !ok || meta.Dist.Tarball == "" {
			return nil, fmt.Errorf("npm metadata missing version %q or tarball", version.Name)
		}
		tarballURL, err := url.Parse(meta.Dist.Tarball)
		if err != nil {
			return nil, errors.New("invalid npm tarball URL")
		}
		baseURL, _ := url.Parse(entry.source + "/")
		tarballURL = baseURL.ResolveReference(tarballURL)
		tgz, status, err := m.download(ctx, tarballURL.String(), entry, "bearer")
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("npm tarball returned HTTP %d", status)
		}
		if err := verifyNPM(tgz, meta.Dist.Shasum, meta.Dist.Integrity); err != nil {
			return nil, err
		}
		tgz, manifest, err := rewriteNPM(tgz, sourceName, targetName, version.Name)
		if err != nil {
			return nil, err
		}
		leaf := strings.TrimPrefix(targetName, "@"+strings.ToLower(m.cfg.Target.Owner)+"/")
		filename := leaf + "-" + version.Name + ".tgz"
		sum := sha1.Sum(tgz)
		integrity := sha512.Sum512(tgz)
		manifest["dist"] = map[string]any{
			"tarball":   entry.target + "/" + targetName + "/-/" + url.PathEscape(filename),
			"shasum":    hex.EncodeToString(sum[:]),
			"integrity": "sha512-" + base64.StdEncoding.EncodeToString(integrity[:]),
		}
		tags := map[string]string{}
		for tag, tagVersion := range packument.DistTags {
			if tagVersion == version.Name {
				tags[tag] = tagVersion
			}
		}
		body, err := json.Marshal(map[string]any{
			"_id": targetName, "name": targetName,
			"versions":  map[string]any{version.Name: manifest},
			"dist-tags": tags,
			"_attachments": map[string]any{filename: map[string]any{
				"content_type": "application/octet-stream",
				"data":         base64.StdEncoding.EncodeToString(tgz),
				"length":       len(tgz),
			}},
		})
		if err != nil {
			return nil, errors.New("encode npm publish body")
		}
		file, err := m.stage(body)
		if err != nil {
			return nil, err
		}
		op := m.upload(http.MethodPut, entry.target+"/"+url.PathEscape(targetName), file, "application/json", "bearer", nil)
		op.description = fmt.Sprintf("publish npm %q version %q", targetName, version.Name)
		ops = append(ops, op)
	}
	return ops, nil
}

func verifyNPM(data []byte, shasum, integrity string) error {
	verified := false
	if shasum != "" {
		actual := sha1.Sum(data)
		if !strings.EqualFold(shasum, hex.EncodeToString(actual[:])) {
			return errors.New("npm tarball SHA-1 mismatch")
		}
		verified = true
	}
	if integrity != "" {
		values := strings.Fields(integrity)
		strengths := map[string]int{"sha1": 1, "sha256": 2, "sha512": 3}
		strongest := ""
		for _, value := range values {
			parts := strings.SplitN(value, "-", 2)
			if len(parts) == 2 && strengths[parts[0]] > strengths[strongest] {
				strongest = parts[0]
			}
		}
		var actual []byte
		switch strongest {
		case "sha512":
			sum := sha512.Sum512(data)
			actual = sum[:]
		case "sha256":
			sum := sha256.Sum256(data)
			actual = sum[:]
		case "sha1":
			sum := sha1.Sum(data)
			actual = sum[:]
		}
		matched := false
		for _, value := range values {
			parts := strings.SplitN(value, "-", 2)
			if len(parts) != 2 || strongest == "" || parts[0] != strongest {
				continue
			}
			expected, err := base64.StdEncoding.DecodeString(parts[1])
			if err == nil && bytes.Equal(expected, actual) {
				matched = true
			}
		}
		if !matched {
			return errors.New("npm tarball integrity mismatch or unsupported integrity algorithm")
		}
		verified = true
	}
	if !verified {
		return errors.New("npm metadata has no supported tarball checksum")
	}
	return nil
}

func rewriteNPM(data []byte, source, target, version string) ([]byte, map[string]any, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, nil, errors.New("invalid npm tarball gzip")
	}
	defer gz.Close()
	reader := tar.NewReader(io.LimitReader(gz, maxArtifact+1))
	var output bytes.Buffer
	writerGzip := gzip.NewWriter(&output)
	writer := tar.NewWriter(writerGzip)
	var manifest map[string]any
	var expanded int64
	for count := 0; ; count++ {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil || count > 100000 {
			return nil, nil, errors.New("invalid or oversized npm tarball")
		}
		clean := path.Clean(header.Name)
		if strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, nil, errors.New("unsafe npm tarball entry")
		}
		expanded += header.Size
		if header.Size < 0 || expanded > maxArtifact {
			return nil, nil, errors.New("npm tarball expanded size exceeds limit")
		}
		if clean == "package/package.json" {
			if manifest != nil || header.Typeflag != tar.TypeReg || header.Size > maxJSON {
				return nil, nil, errors.New("invalid npm package.json entry")
			}
			body, err := io.ReadAll(reader)
			if err != nil || json.Unmarshal(body, &manifest) != nil || manifest == nil {
				return nil, nil, errors.New("invalid npm package.json")
			}
			if manifest["name"] != source || manifest["version"] != version {
				return nil, nil, errors.New("npm package.json name/version differs from inventory")
			}
			manifest["name"] = target
			for key := range manifest {
				if strings.HasPrefix(key, "_") || key == "dist" || key == "publishConfig" {
					delete(manifest, key)
				}
			}
			body, _ = json.Marshal(manifest)
			header.Size = int64(len(body))
			// PAX size records must agree with the rewritten header.
			delete(header.PAXRecords, "size")
			if writer.WriteHeader(header) != nil {
				return nil, nil, errors.New("rewrite npm tarball header")
			}
			if _, err := writer.Write(body); err != nil {
				return nil, nil, errors.New("rewrite npm manifest")
			}
		} else {
			if writer.WriteHeader(header) != nil {
				return nil, nil, errors.New("rewrite npm tarball header")
			}
			if _, err := io.Copy(writer, reader); err != nil {
				return nil, nil, errors.New("rewrite npm tarball content")
			}
		}
	}
	if manifest == nil {
		return nil, nil, errors.New("npm tarball has no package/package.json")
	}
	if writer.Close() != nil || writerGzip.Close() != nil {
		return nil, nil, errors.New("finalize npm tarball")
	}
	return output.Bytes(), manifest, nil
}
