// Package packages inventories organization-owned GitHub Packages and copies
// published versions without deleting or modifying the source.
//
// The REST inventory includes active organization-owned versions only, not
// user-owned or deleted packages. Containers require skopeo and preserve
// manifests/digests and tags, but not OCI referrers or signatures. npm publishes
// repacked tarballs with the target scope, recalculated checksums and dist-tags;
// publishConfig is removed and dependency/repository references are unchanged.
// NuGet copies .nupkg archives through v3 service-index discovery, not symbol
// packages. RubyGems discovers variants using Bundler's /info/{name} compact
// index, with an optional /api/v1/versions/{name}.json fallback when the compact
// endpoint is unavailable, and copies each reported variant byte-for-byte.
// Maven supports release POMs and
// primary jar/war/ear/aar/zip artifacts, plus standard sources/javadoc JARs,
// regenerated checksums and merged version metadata; snapshots, custom
// classifiers, Gradle metadata, property-based coordinates and signatures are
// unsupported. NuGet unlisted status cannot be inferred from REST. Applying
// Maven or NuGet migrations therefore requires Config.AllowIncomplete.
// Target registries/repositories must already exist and permit
// native uploads; existing version conflicts are errors, never silently skipped.
//
// Registry requests require HTTPS, except loopback HTTP for local testing.
// Downloads may follow redirects but never forward credentials across origins.
// Authenticated NuGet service resources must stay on the configured origin.
// Apply uses a private .gh-packages-* staging directory in the working directory,
// ignores its contents in Git, removes it on return, and limits each downloaded
// artifact to 1 GiB.
package packages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Endpoint keeps API and registry authentication separate from the other endpoint.
// APIURL defaults to https://api.github.com. RegistryURL is an ecosystem root:
// an npm registry, Maven repository, NuGet v3 service index, RubyGems owner root,
// or HTTPS container registry/namespace. It accepts {owner}, {repository}, and
// {type}. {repository} comes from the source package's linked repository, whose
// name is reused on the target. An override applies to every selected type.
// Non-GitHub.com API hosts require an explicit RegistryURL.
type Endpoint struct {
	APIURL      string
	RegistryURL string
	Owner       string
	Token       string
	// Username is the token's account login for registry Basic authentication.
	// When empty, apply resolves it using this endpoint's GET /user API.
	Username string
}

// Config selects active organization packages. Empty Types means all five
// supported ecosystems; empty Names means all packages. Names match the exact
// REST package name. Apply=false inventories and prints a plan only.
type Config struct {
	Source Endpoint
	Target Endpoint
	Types  []string
	Names  []string
	Apply  bool
	// AllowIncomplete explicitly accepts the Maven asset-discovery and NuGet
	// listing/symbol limitations. Required to apply either of these types.
	AllowIncomplete bool
}

type packageInfo struct {
	Name        string `json:"name"`
	PackageType string `json:"package_type"`
	Repository  struct {
		Name string `json:"name"`
	} `json:"repository"`
}

type versionInfo struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Metadata struct {
		Container struct {
			Tags []string `json:"tags"`
		} `json:"container"`
	} `json:"metadata"`
}

type inventoryEntry struct {
	pkg      packageInfo
	versions []versionInfo
	source   string
	target   string
}

type operation struct {
	description string
	apply       func(context.Context) error
}

type migrator struct {
	cfg    Config
	client *http.Client
	dir    string
}

var supportedTypes = []string{"container", "npm", "maven", "nuget", "rubygems"}
var ownerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)
var accountLoginPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

const maxJSON = 32 << 20
const maxArtifact = 1 << 30

// Run validates both endpoints, inventories all selected versions, and, only
// when Apply is true, stages native artifacts before publishing any of them.
// A failure stops immediately; already published target versions are not rolled
// back. Package visibility, ACLs, repository associations, downloads, signatures,
// and ecosystem-specific auxiliary metadata are not copied.
func Run(ctx context.Context, cfg Config, out io.Writer) (err error) {
	if out == nil {
		out = io.Discard
	}
	defer func() {
		if err != nil {
			// Neither remote responses nor subprocess output is included in errors.
			message := err.Error()
			for _, token := range []string{cfg.Source.Token, cfg.Target.Token} {
				if token != "" {
					message = strings.ReplaceAll(message, token, "[REDACTED]")
				}
			}
			if message != err.Error() {
				err = errors.New(message)
			}
		}
	}()
	if err = validateConfig(&cfg); err != nil {
		return err
	}
	m := &migrator{
		cfg: cfg,
		client: &http.Client{
			Timeout: 10 * time.Minute,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	entries, err := m.inventory(ctx)
	if err != nil {
		return err
	}
	total := 0
	for _, entry := range entries {
		for _, version := range entry.versions {
			if _, err := fmt.Fprintf(out, "%s %q version %q\n", entry.pkg.PackageType, entry.pkg.Name, version.Name); err != nil {
				return err
			}
			total++
		}
	}
	if _, err := fmt.Fprintf(out, "Plan: %d package(s), %d active version(s); source is never modified.\n", len(entries), total); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "Migration boundaries: registry permissions, visibility, repository associations, and statistics are not replicated; embedded source URLs and dependencies remain unchanged. Container referrers/signatures and npm signatures are not copied. NuGet listing/unlisted state and symbols are not copied. Maven supports releases, POMs, primary archives, and standard sources/javadoc only (no snapshots, custom classifiers, Gradle metadata, or signatures). RubyGems requires a compact index or optional versions JSON API and copies embedded gem metadata byte-for-byte, not registry-side metadata."); err != nil {
		return err
	}
	if !cfg.Apply {
		_, err := fmt.Fprintln(out, "Dry run: no registry downloads or writes performed; artifact and tool validation occurs with --apply.")
		return err
	}
	if total == 0 {
		return nil
	}
	if !cfg.AllowIncomplete {
		for _, entry := range entries {
			if len(entry.versions) != 0 && contains([]string{"maven", "nuget"}, entry.pkg.PackageType) {
				return fmt.Errorf("%s migration cannot guarantee complete registry fidelity; --allow-incomplete is required to accept the reported artifact/metadata limitations", entry.pkg.PackageType)
			}
		}
	}
	needsLogin := false
	for _, entry := range entries {
		if len(entry.versions) != 0 && contains([]string{"container", "maven", "nuget", "rubygems"}, entry.pkg.PackageType) {
			needsLogin = true
		}
	}
	if needsLogin {
		for _, ep := range []*Endpoint{&m.cfg.Source, &m.cfg.Target} {
			if err := m.resolveUsername(ctx, ep); err != nil {
				return err
			}
		}
	}
	// Keep credentials and staged packages private and on the caller's filesystem,
	// rather than in a potentially shared operating-system temporary directory.
	m.dir, err = os.MkdirTemp(".", ".gh-packages-")
	if err != nil {
		return errors.New("create private staging directory")
	}
	defer os.RemoveAll(m.dir)
	if err := os.WriteFile(filepath.Join(m.dir, ".gitignore"), []byte("*\n"), 0600); err != nil {
		return errors.New("protect staging directory from Git")
	}
	var operations []operation
	for _, entry := range entries {
		ops, err := m.prepare(ctx, entry)
		if err != nil {
			return fmt.Errorf("prepare %s package %q: %w", entry.pkg.PackageType, entry.pkg.Name, err)
		}
		operations = append(operations, ops...)
	}
	for _, op := range operations {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := op.apply(ctx); err != nil {
			return fmt.Errorf("%s: %w (earlier target writes may have succeeded; source is unchanged)", op.description, err)
		}
	}
	_, err = fmt.Fprintln(out, "Migration completed.")
	return err
}

func validateConfig(cfg *Config) error {
	for _, item := range []struct {
		name string
		ep   *Endpoint
	}{{"source", &cfg.Source}, {"target", &cfg.Target}} {
		ep := item.ep
		if !ownerPattern.MatchString(ep.Owner) || len(ep.Owner) > 100 {
			return fmt.Errorf("%s owner must be an organization login", item.name)
		}
		if strings.TrimSpace(ep.Token) == "" || strings.ContainsAny(ep.Token, "\r\n") {
			return fmt.Errorf("%s token is required and must not contain newlines", item.name)
		}
		if ep.Username != "" && !accountLoginPattern.MatchString(ep.Username) {
			return fmt.Errorf("%s username must be the token account's login", item.name)
		}
		if ep.APIURL == "" {
			ep.APIURL = "https://api.github.com"
		}
		u, err := checkedURL(ep.APIURL)
		if err != nil || (u != nil && (u.RawQuery != "" || u.Fragment != "")) {
			return fmt.Errorf("%s API URL must be an HTTPS base URL without credentials, query, or fragment", item.name)
		}
		ep.APIURL = strings.TrimRight(ep.APIURL, "/")
		if ep.RegistryURL == "" && !strings.EqualFold(u.Host, "api.github.com") {
			return fmt.Errorf("%s registry URL is required for non-GitHub.com API hosts", item.name)
		}
		if ep.RegistryURL != "" {
			value := strings.NewReplacer("{owner}", ep.Owner, "{repository}", "repository", "{type}", "npm").Replace(ep.RegistryURL)
			u, err := checkedURL(value)
			if err != nil || strings.ContainsAny(value, "{}") || (u != nil && (u.RawQuery != "" || u.Fragment != "")) {
				return fmt.Errorf("%s registry URL must be an HTTPS URL with only {owner}, {repository}, or {type} placeholders", item.name)
			}
		}
	}
	if len(cfg.Types) == 0 {
		cfg.Types = append([]string(nil), supportedTypes...)
	}
	seen := map[string]bool{}
	for _, kind := range cfg.Types {
		if !contains(supportedTypes, kind) {
			return fmt.Errorf("unsupported package type %q", kind)
		}
		if seen[kind] {
			return fmt.Errorf("duplicate package type %q", kind)
		}
		seen[kind] = true
	}
	for _, name := range cfg.Names {
		if name == "" || strings.ContainsAny(name, "\r\n\x00") {
			return errors.New("package names must be nonempty and contain no control characters")
		}
	}
	return nil
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func checkedURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" {
		return nil, errors.New("invalid URL")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")) {
		return nil, errors.New("HTTPS is required (HTTP is allowed only on loopback)")
	}
	return u, nil
}

func sameOrigin(a, b string) bool {
	x, ex := url.Parse(a)
	y, ey := url.Parse(b)
	if ex != nil || ey != nil || x.Hostname() == "" || y.Hostname() == "" ||
		!strings.EqualFold(x.Scheme, y.Scheme) || !strings.EqualFold(x.Hostname(), y.Hostname()) {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		switch strings.ToLower(u.Scheme) {
		case "https":
			return "443"
		case "http":
			return "80"
		default:
			return ""
		}
	}
	return port(x) == port(y)
}

func registryURL(ep Endpoint, pkg packageInfo) (string, error) {
	template := ep.RegistryURL
	owner := ep.Owner
	if template == "" {
		owner = strings.ToLower(owner)
		template = map[string]string{
			"container": "https://ghcr.io/{owner}",
			"npm":       "https://npm.pkg.github.com",
			"maven":     "https://maven.pkg.github.com/{owner}/{repository}",
			"nuget":     "https://nuget.pkg.github.com/{owner}/index.json",
			"rubygems":  "https://rubygems.pkg.github.com/{owner}",
		}[pkg.PackageType]
	}
	if strings.Contains(template, "{repository}") && !safeSegment(pkg.Repository.Name) {
		return "", errors.New("registry URL requires a linked repository with a valid name; supply a repository-specific registry URL")
	}
	result := strings.NewReplacer("{owner}", owner, "{repository}", pkg.Repository.Name, "{type}", pkg.PackageType).Replace(template)
	u, err := checkedURL(result)
	if err != nil || (u != nil && (u.RawQuery != "" || u.Fragment != "")) {
		return "", errors.New("invalid expanded registry URL")
	}
	return strings.TrimRight(result, "/"), nil
}

func safeSegment(value string) bool {
	return value != "" && value != "." && value != ".." && !strings.ContainsAny(value, "/\\\x00\r\n?#")
}

func (m *migrator) inventory(ctx context.Context) ([]inventoryEntry, error) {
	var entries []inventoryEntry
	found := map[string]bool{}
	for _, kind := range m.cfg.Types {
		var packages []packageInfo
		base := m.cfg.Source.APIURL + "/orgs/" + url.PathEscape(m.cfg.Source.Owner) + "/packages"
		if err := m.pages(ctx, base, url.Values{"package_type": {kind}}, &packages); err != nil {
			return nil, fmt.Errorf("inventory %s packages: %w", kind, err)
		}
		for _, pkg := range packages {
			if len(m.cfg.Names) != 0 && !contains(m.cfg.Names, pkg.Name) {
				continue
			}
			if pkg.Name == "" || (pkg.PackageType != "" && pkg.PackageType != kind) {
				return nil, errors.New("invalid package inventory response")
			}
			pkg.PackageType = kind
			found[pkg.Name] = true
			var versions []versionInfo
			base := m.cfg.Source.APIURL + "/orgs/" + url.PathEscape(m.cfg.Source.Owner) + "/packages/" + kind + "/" + url.PathEscape(pkg.Name) + "/versions"
			if err := m.pages(ctx, base, url.Values{"state": {"active"}}, &versions); err != nil {
				return nil, fmt.Errorf("inventory versions of %q: %w", pkg.Name, err)
			}
			source, err := registryURL(m.cfg.Source, pkg)
			if err != nil {
				return nil, err
			}
			target, err := registryURL(m.cfg.Target, pkg)
			if err != nil {
				return nil, err
			}
			sourceURL, _ := url.Parse(source)
			targetURL, _ := url.Parse(target)
			sameLocation := sameOrigin(source, target) && strings.TrimRight(sourceURL.Path, "/") == strings.TrimRight(targetURL.Path, "/")
			if kind == "container" {
				if _, _, err := containerLocation(source); err != nil {
					return nil, err
				}
				if _, _, err := containerLocation(target); err != nil {
					return nil, err
				}
				sameLocation = sameOrigin(source, target) && strings.Trim(sourceURL.Path, "/") == strings.Trim(targetURL.Path, "/")
			}
			if sameLocation && (kind != "npm" || strings.EqualFold(m.cfg.Source.Owner, m.cfg.Target.Owner)) {
				return nil, errors.New("source and target package registry locations are identical")
			}
			for _, version := range versions {
				if version.Name == "" {
					return nil, fmt.Errorf("package %q has an unnamed version", pkg.Name)
				}
			}
			sort.Slice(versions, func(i, j int) bool { return versions[i].Name < versions[j].Name })
			entries = append(entries, inventoryEntry{pkg: pkg, versions: versions, source: source, target: target})
		}
	}
	for _, name := range m.cfg.Names {
		if !found[name] {
			return nil, fmt.Errorf("selected package %q not found in the selected types", name)
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].pkg.PackageType+"/"+entries[i].pkg.Name < entries[j].pkg.PackageType+"/"+entries[j].pkg.Name
	})
	return entries, nil
}

func (m *migrator) pages(ctx context.Context, base string, query url.Values, output any) error {
	// Numbered pagination avoids trusting remote Link headers with API credentials.
	var all []json.RawMessage
	for page := 1; ; page++ {
		query.Set("per_page", "100")
		query.Set("page", strconv.Itoa(page))
		data, status, err := m.get(ctx, base+"?"+query.Encode(), m.cfg.Source, "api", maxJSON)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("API returned HTTP %d", status)
		}
		var batch []json.RawMessage
		if err := json.Unmarshal(data, &batch); err != nil || string(data) == "null" {
			return errors.New("invalid API inventory JSON")
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			break
		}
	}
	data, _ := json.Marshal(all)
	if err := json.Unmarshal(data, output); err != nil {
		return errors.New("invalid API inventory objects")
	}
	return nil
}

func auth(req *http.Request, ep Endpoint, mode string) {
	switch mode {
	case "basic":
		req.SetBasicAuth(ep.Username, ep.Token)
	case "api", "bearer":
		req.Header.Set("Authorization", "Bearer "+ep.Token)
	}

	if mode == "api" {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
}

func (m *migrator) resolveUsername(ctx context.Context, ep *Endpoint) error {
	if ep.Username != "" {
		return nil
	}
	data, status, err := m.get(ctx, ep.APIURL+"/user", *ep, "api", maxJSON)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("resolve registry account using GET /user: HTTP %d; supply the token account's username explicitly", status)
	}
	var user struct {
		Login string `json:"login"`
	}
	if json.Unmarshal(data, &user) != nil || !accountLoginPattern.MatchString(user.Login) {
		return errors.New("GET /user did not return a valid account login; supply the token account's username explicitly")
	}
	ep.Username = user.Login
	return nil
}

// get follows download redirects, but once a redirect crosses origins the
// credential is permanently stripped, even if a later hop returns to the origin.
func (m *migrator) get(ctx context.Context, raw string, ep Endpoint, mode string, limit int64) ([]byte, int, error) {
	origin := ep.APIURL
	if mode != "api" {
		origin = ep.RegistryURL
	}
	authorized := sameOrigin(raw, origin)
	for hops := 0; hops < 6; hops++ {
		if _, err := checkedURL(raw); err != nil {
			return nil, 0, errors.New("refusing unsafe download URL")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
		if err != nil {
			return nil, 0, errors.New("invalid download request")
		}
		if authorized {
			auth(req, ep, mode)
		}
		resp, err := m.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			return nil, 0, errors.New("HTTP download failed")
		}
		if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
			location, err := resp.Location()
			resp.Body.Close()
			if err != nil || mode == "api" {
				return nil, resp.StatusCode, errors.New("unexpected or invalid HTTP redirect")
			}
			authorized = authorized && sameOrigin(raw, location.String())
			raw = location.String()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		resp.Body.Close()
		if err != nil {
			return nil, resp.StatusCode, errors.New("read download failed")
		}
		if int64(len(data)) > limit {
			return nil, resp.StatusCode, errors.New("download exceeds size limit")
		}
		return data, resp.StatusCode, nil
	}
	return nil, 0, errors.New("too many download redirects")
}

func (m *migrator) download(ctx context.Context, raw string, entry inventoryEntry, mode string) ([]byte, int, error) {
	ep := m.cfg.Source
	ep.RegistryURL = entry.source
	return m.get(ctx, raw, ep, mode, maxArtifact)
}

func (m *migrator) stage(data []byte) (string, error) {
	f, err := os.CreateTemp(m.dir, "artifact-")
	if err != nil {
		return "", errors.New("create staged artifact")
	}
	name := f.Name()
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		return "", errors.New("write staged artifact")
	}
	return name, nil
}

func (m *migrator) upload(method, raw, file, contentType, mode string, extra http.Header) operation {
	return operation{description: "publish staged artifact", apply: func(ctx context.Context) error {
		f, err := os.Open(filepath.Clean(file))
		if err != nil {
			return errors.New("open staged artifact")
		}
		defer f.Close()
		stat, err := f.Stat()
		if err != nil {
			return errors.New("stat staged artifact")
		}
		req, err := http.NewRequestWithContext(ctx, method, raw, f)
		if err != nil {
			return errors.New("invalid publish request")
		}
		req.ContentLength = stat.Size()
		auth(req, m.cfg.Target, mode)
		req.Header.Set("Content-Type", contentType)
		for key, values := range extra {
			req.Header[key] = values
		}
		resp, err := m.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("HTTP publish failed")
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return fmt.Errorf("registry publish returned HTTP %d", resp.StatusCode)
		}
		return nil
	}}
}

func (m *migrator) prepare(ctx context.Context, entry inventoryEntry) ([]operation, error) {
	switch entry.pkg.PackageType {
	case "container":
		return m.prepareContainer(entry)
	case "npm":
		return m.prepareNPM(ctx, entry)
	case "nuget":
		return m.prepareNuGet(ctx, entry)
	case "rubygems":
		return m.prepareGems(ctx, entry)
	case "maven":
		return m.prepareMaven(ctx, entry)
	default:
		return nil, errors.New("unsupported package type")
	}
}
