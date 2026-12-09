package packages

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var nugetIDPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func (m *migrator) nugetResources(ctx context.Context, base string, ep Endpoint) (string, string, error) {
	ep.RegistryURL = base
	data, status, err := m.get(ctx, base, ep, "basic", maxJSON)
	if err != nil {
		return "", "", err
	}
	if status != http.StatusOK {
		return "", "", fmt.Errorf("NuGet service index returned HTTP %d", status)
	}
	var index struct {
		Resources []struct {
			ID   string `json:"@id"`
			Type string `json:"@type"`
		} `json:"resources"`
	}
	if json.Unmarshal(data, &index) != nil {
		return "", "", errors.New("invalid NuGet service index")
	}
	var download, publish string
	for _, resource := range index.Resources {
		if strings.HasPrefix(resource.Type, "PackageBaseAddress/") {
			download, err = resolveResource(base, resource.ID)
		} else if strings.HasPrefix(resource.Type, "PackagePublish/") {
			publish, err = resolveResource(base, resource.ID)
		}
		if err != nil {
			return "", "", err
		}
	}
	return strings.TrimRight(download, "/"), publish, nil
}

func (m *migrator) prepareNuGet(ctx context.Context, entry inventoryEntry) ([]operation, error) {
	if !nugetIDPattern.MatchString(entry.pkg.Name) || !safeSegment(entry.pkg.Name) {
		return nil, errors.New("invalid NuGet package ID")
	}
	download, _, err := m.nugetResources(ctx, entry.source, m.cfg.Source)
	if err != nil {
		return nil, err
	}
	_, publish, err := m.nugetResources(ctx, entry.target, m.cfg.Target)
	if err != nil {
		return nil, err
	}
	if download == "" || publish == "" {
		return nil, errors.New("NuGet service index is missing PackageBaseAddress or PackagePublish")
	}
	var ops []operation
	for _, version := range entry.versions {
		if !safeSegment(version.Name) {
			return nil, errors.New("invalid NuGet version")
		}
		name, number := strings.ToLower(entry.pkg.Name), normalizeNuGetVersion(version.Name)
		filename := name + "." + number + ".nupkg"
		raw := download + "/" + url.PathEscape(name) + "/" + url.PathEscape(number) + "/" + url.PathEscape(filename)
		data, status, err := m.download(ctx, raw, entry, "basic")
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("NuGet package returned HTTP %d", status)
		}
		if err := validateNuGet(data, entry.pkg.Name, version.Name); err != nil {
			return nil, err
		}
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", `form-data; name="package"; filename="package.nupkg"`)
		header.Set("Content-Type", "application/octet-stream")
		part, err := writer.CreatePart(header)
		if err != nil {
			return nil, errors.New("encode NuGet multipart upload")
		}
		if _, err := part.Write(data); err != nil {
			return nil, errors.New("encode NuGet package")
		}
		if err := writer.Close(); err != nil {
			return nil, errors.New("finalize NuGet multipart upload")
		}
		file, err := m.stage(body.Bytes())
		if err != nil {
			return nil, err
		}
		headers := make(http.Header)
		headers.Set("X-NuGet-ApiKey", m.cfg.Target.Token)
		op := m.upload(http.MethodPut, publish, file, writer.FormDataContentType(), "basic", headers)
		op.description = fmt.Sprintf("publish NuGet %q version %q", entry.pkg.Name, version.Name)
		ops = append(ops, op)
	}
	return ops, nil
}

func validateNuGet(data []byte, name, version string) error {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return errors.New("invalid NuGet package ZIP")
	}
	found := false
	for _, file := range reader.File {
		if strings.Contains(file.Name, "/") || !strings.HasSuffix(strings.ToLower(file.Name), ".nuspec") {
			continue
		}
		if found || file.UncompressedSize64 > maxJSON {
			return errors.New("ambiguous or oversized NuGet nuspec")
		}
		found = true
		r, err := file.Open()
		if err != nil {
			return errors.New("read NuGet nuspec")
		}
		body, err := io.ReadAll(io.LimitReader(r, maxJSON+1))
		r.Close()
		if err != nil || len(body) > maxJSON {
			return errors.New("read NuGet nuspec")
		}
		var spec struct {
			Metadata struct {
				ID      string `xml:"id"`
				Version string `xml:"version"`
			} `xml:"metadata"`
		}
		if xml.Unmarshal(body, &spec) != nil || !strings.EqualFold(spec.Metadata.ID, name) || normalizeNuGetVersion(spec.Metadata.Version) != normalizeNuGetVersion(version) {
			return errors.New("NuGet nuspec ID/version differs from inventory")
		}
	}
	if !found {
		return errors.New("NuGet package has no root nuspec")
	}
	return nil
}

func normalizeNuGetVersion(value string) string {
	value = strings.ToLower(value)
	// NuGet ignores SemVer build metadata and normalizes trailing fourth zeros.
	value = strings.SplitN(value, "+", 2)[0]
	parts := strings.SplitN(value, "-", 2)
	core := strings.Split(parts[0], ".")
	for i, part := range core {
		if number, err := strconv.ParseUint(part, 10, 64); err == nil {
			core[i] = strconv.FormatUint(number, 10)
		}
	}
	for len(core) > 3 && core[len(core)-1] == "0" {
		core = core[:len(core)-1]
	}
	for len(core) < 3 {
		core = append(core, "0")
	}
	value = strings.Join(core, ".")
	if len(parts) == 2 {
		value += "-" + parts[1]
	}
	return value
}
