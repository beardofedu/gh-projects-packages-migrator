package packages

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func testConfig(base, kind string) Config {
	return Config{
		Source:          Endpoint{APIURL: base, RegistryURL: base + "/source", Owner: "source", Token: "source-secret", Username: "source-user"},
		Target:          Endpoint{APIURL: base, RegistryURL: base + "/target", Owner: "target", Token: "target-secret", Username: "target-user"},
		Types:           []string{kind},
		Apply:           true,
		AllowIncomplete: true,
	}
}

func serveInventory(t *testing.T, w http.ResponseWriter, r *http.Request, kind, name string, versions []versionInfo) bool {
	t.Helper()
	if !strings.HasPrefix(r.URL.Path, "/orgs/source/packages") {
		return false
	}
	if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer source-secret" {
		t.Error("API inventory must be read-only and use source credentials")
	}
	if strings.HasSuffix(r.URL.Path, "/versions") {
		_ = json.NewEncoder(w).Encode(versions)
	} else {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"name": name, "package_type": kind, "repository": map[string]string{"name": "repo"}}})
	}
	return true
}

func assertBasic(t *testing.T, r *http.Request, user, token string) {
	t.Helper()
	gotUser, gotToken, ok := r.BasicAuth()
	if !ok || gotUser != user || gotToken != token {
		t.Error("registry used incorrect Basic credentials")
	}
}

func localDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(".", ".packages-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	absolute, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	return absolute
}

func tgz(t *testing.T, name, version string) []byte {
	t.Helper()
	var output bytes.Buffer
	gz := gzip.NewWriter(&output)
	tw := tar.NewWriter(gz)
	body, _ := json.Marshal(map[string]any{
		"name": name, "version": version,
		"dependencies":  map[string]string{"@source/dependency": "^1"},
		"publishConfig": map[string]string{"registry": "https://source.example"},
	})
	for _, file := range []struct {
		name string
		body []byte
	}{{"package/package.json", body}, {"package/index.js", []byte("module.exports = 42;")}} {
		if err := tw.WriteHeader(&tar.Header{Name: file.name, Size: int64(len(file.body)), Mode: 0644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(file.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func zipData(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	for name, body := range files {
		file, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(file, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func gemData(t *testing.T) []byte {
	t.Helper()
	var output bytes.Buffer
	writer := tar.NewWriter(&output)
	for _, name := range []string{"metadata.gz", "data.tar.gz"} {
		var compressed bytes.Buffer
		gz := gzip.NewWriter(&compressed)
		_, _ = gz.Write([]byte("fixture"))
		_ = gz.Close()
		if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(compressed.Len())}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(compressed.Bytes()); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func TestDryRunPaginatesPackagesAndVersions(t *testing.T) {
	var packagePages, versionPages atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer source-secret" {
			t.Error("unexpected API method or credentials")
		}
		if r.URL.Query().Get("per_page") != "100" {
			t.Error("missing page size")
		}
		if strings.HasSuffix(r.URL.Path, "/versions") {
			versionPages.Add(1)
			var versions []versionInfo
			count := 100
			if r.URL.Query().Get("page") == "2" {
				count = 1
			}
			for i := 0; i < count; i++ {
				versions = append(versions, versionInfo{Name: fmt.Sprintf("%s.%d.0", r.URL.Query().Get("page"), i)})
			}
			_ = json.NewEncoder(w).Encode(versions)
			return
		}
		if r.URL.Path != "/orgs/source/packages" || r.URL.Query().Get("package_type") != "npm" {
			t.Errorf("unexpected registry request during dry run: %s", r.URL.Path)
		}
		packagePages.Add(1)
		packages := []map[string]string{}
		if r.URL.Query().Get("page") == "1" {
			packages = append(packages, map[string]string{"name": "wanted", "package_type": "npm"})
			for i := 1; i < 100; i++ {
				packages = append(packages, map[string]string{"name": fmt.Sprintf("other-%d", i), "package_type": "npm"})
			}
		}
		_ = json.NewEncoder(w).Encode(packages)
	}))
	defer server.Close()
	cfg := testConfig(server.URL, "npm")
	cfg.Apply, cfg.Names = false, []string{"wanted"}
	var output bytes.Buffer
	if err := Run(context.Background(), cfg, &output); err != nil {
		t.Fatal(err)
	}
	if packagePages.Load() != 2 || versionPages.Load() != 2 || !strings.Contains(output.String(), "101 active version(s)") {
		t.Fatalf("pagination incomplete: package=%d versions=%d", packagePages.Load(), versionPages.Load())
	}
}

func TestInventoryRejectsNullPages(t *testing.T) {
	for _, scope := range []string{"packages", "versions"} {
		for _, page := range []string{"1", "2"} {
			for _, body := range []string{"null", "null\n", " \t null \r\n"} {
				t.Run(fmt.Sprintf("%s/page%s/%q", scope, page, body), func(t *testing.T) {
					var writes atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method != http.MethodGet {
							writes.Add(1)
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						versions := strings.HasSuffix(r.URL.Path, "/versions")
						isTarget := (scope == "versions") == versions
						if isTarget && r.URL.Query().Get("page") == page {
							_, _ = io.WriteString(w, body)
							return
						}
						if versions {
							batch := make([]versionInfo, 100)
							for i := range batch {
								batch[i].Name = fmt.Sprintf("1.0.%d", i)
							}
							_ = json.NewEncoder(w).Encode(batch)
							return
						}
						batch := []packageInfo{{Name: "wanted", PackageType: "npm"}}
						if scope == "packages" {
							for i := 1; i < 100; i++ {
								batch = append(batch, packageInfo{Name: fmt.Sprintf("other-%d", i), PackageType: "npm"})
							}
						}
						_ = json.NewEncoder(w).Encode(batch)
					}))
					defer server.Close()
					cfg := testConfig(server.URL, "npm")
					cfg.Names = []string{"wanted"}
					var out bytes.Buffer
					err := Run(context.Background(), cfg, &out)
					if err == nil || !strings.Contains(err.Error(), "invalid API inventory JSON") {
						t.Fatalf("null %s page %s was not rejected: %v", scope, page, err)
					}
					if writes.Load() != 0 || strings.Contains(out.String(), "Migration completed.") {
						t.Fatalf("invalid inventory allowed publication or completion: %s", out.String())
					}
				})
			}
		}
	}
}

func TestInventoryAcceptsEmptyPages(t *testing.T) {
	for _, scope := range []string{"packages", "versions"} {
		t.Run(scope, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if scope == "versions" && !strings.HasSuffix(r.URL.Path, "/versions") {
					_, _ = io.WriteString(w, `[{"name":"wanted","package_type":"npm"}]`)
					return
				}
				_, _ = io.WriteString(w, " \n[]\t")
			}))
			defer server.Close()
			cfg := testConfig(server.URL, "npm")
			cfg.Apply = false
			var out bytes.Buffer
			if err := Run(context.Background(), cfg, &out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "0 active version(s)") {
				t.Fatalf("empty inventory was not reported: %s", out.String())
			}
		})
	}
}

func TestValidationBeforeRequests(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*Config)
	}{
		{"unknown type", func(c *Config) { c.Types = []string{"docker"} }},
		{"empty target token", func(c *Config) { c.Target.Token = "" }},
		{"unsafe registry", func(c *Config) { c.Target.RegistryURL = "https://user:secret@example.com" }},
		{"unknown placeholder", func(c *Config) { c.Target.RegistryURL = "https://example.com/{bad}" }},
		{"nonpublic defaults", func(c *Config) { c.Source.RegistryURL = "" }},
		{"invalid owner", func(c *Config) { c.Source.Owner = "../source" }},
		{"managed username as organization", func(c *Config) { c.Source.Owner = "mona-cat_octo" }},
		{"invalid username", func(c *Config) { c.Target.Username = "user:password" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(500)
			}))
			defer server.Close()
			cfg := testConfig(server.URL, "npm")
			test.change(&cfg)
			if err := Run(context.Background(), cfg, io.Discard); err == nil {
				t.Fatal("expected validation failure")
			}
			if requests.Load() != 0 {
				t.Fatal("invalid configuration reached the network")
			}
		})
	}
}

func TestNPMMigrationRewritesScopeAndPublishesAllVersions(t *testing.T) {
	versions := []versionInfo{{Name: "1.0.0"}, {Name: "2.0.0"}}
	archives := map[string][]byte{"1.0.0": tgz(t, "@source/widget", "1.0.0"), "2.0.0": tgz(t, "@source/widget", "2.0.0")}
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveInventory(t, w, r, "npm", "widget", versions) {
			return
		}
		switch {
		case r.URL.Path == "/source/@source/widget":
			if r.Header.Get("Authorization") != "Bearer source-secret" {
				t.Error("npm metadata used incorrect source token")
			}
			packument := map[string]any{"versions": map[string]any{}, "dist-tags": map[string]string{"latest": "2.0.0", "legacy": "1.0.0"}}
			for version, data := range archives {
				sum := sha1.Sum(data)
				packument["versions"].(map[string]any)[version] = map[string]any{"dist": map[string]string{
					"tarball": "/source/" + version + ".tgz", "shasum": hex.EncodeToString(sum[:]),
				}}
			}
			_ = json.NewEncoder(w).Encode(packument)
		case strings.HasSuffix(r.URL.Path, ".tgz"):
			if r.Header.Get("Authorization") != "Bearer source-secret" {
				t.Error("npm tarball used incorrect source token")
			}
			_, _ = w.Write(archives[strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/source/"), ".tgz")])
		case r.URL.Path == "/target/@target/widget" && r.Method == http.MethodPut:
			if r.Header.Get("Authorization") != "Bearer target-secret" {
				t.Error("npm publish used incorrect target token")
			}
			var body struct {
				Name        string                           `json:"name"`
				Versions    map[string]map[string]any        `json:"versions"`
				Tags        map[string]string                `json:"dist-tags"`
				Attachments map[string]struct{ Data string } `json:"_attachments"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.Name != "@target/widget" || len(body.Versions) != 1 || len(body.Tags) != 1 {
				t.Error("incorrect npm publish metadata")
			}
			for version := range body.Versions {
				expectedTag := "legacy"
				if version == "2.0.0" {
					expectedTag = "latest"
				}
				if body.Tags[expectedTag] != version {
					t.Error("npm dist-tag did not retain its original version mapping")
				}
				for _, attachment := range body.Attachments {
					data, err := base64.StdEncoding.DecodeString(attachment.Data)
					if err != nil {
						t.Error(err)
					}
					_, manifest, err := rewriteNPM(data, "@target/widget", "@target/widget", version)
					if err != nil {
						t.Error(err)
					}
					dependencies, _ := manifest["dependencies"].(map[string]any)
					if dependencies["@source/dependency"] != "^1" {
						t.Error("dependency references must not be silently rewritten")
					}
					if _, exists := manifest["publishConfig"]; exists {
						t.Error("source publishConfig leaked into the migrated tarball")
					}
				}
			}
			writes.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	if err := Run(context.Background(), testConfig(server.URL, "npm"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if writes.Load() != 2 {
		t.Fatalf("published %d versions, want 2", writes.Load())
	}
}

func TestPrepareFailureDoesNotPublishEarlierVersions(t *testing.T) {
	archive := tgz(t, "@source/widget", "1.0.0")
	sum := sha1.Sum(archive)
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		if serveInventory(t, w, r, "npm", "widget", []versionInfo{{Name: "1.0.0"}, {Name: "2.0.0"}}) {
			return
		}
		if strings.HasSuffix(r.URL.Path, ".tgz") {
			_, _ = w.Write(archive)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"versions": map[string]any{"1.0.0": map[string]any{"dist": map[string]string{
			"tarball": "/source/one.tgz", "shasum": hex.EncodeToString(sum[:]),
		}}}})
	}))
	defer server.Close()
	err := Run(context.Background(), testConfig(server.URL, "npm"), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "missing version") {
		t.Fatalf("expected missing version error, got %v", err)
	}
	if writes.Load() != 0 {
		t.Fatal("preflight failure allowed partial publication")
	}
}

func TestStagingIgnoredBeforeArtifactPreparation(t *testing.T) {
	var stagingDir string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveInventory(t, w, r, "npm", "widget", []versionInfo{{Name: "1.0.0"}}) {
			return
		}
		dirs, err := filepath.Glob(".gh-packages-*")
		if err != nil || len(dirs) != 1 {
			t.Errorf("expected one private staging directory: %v %v", dirs, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		stagingDir = dirs[0]
		entries, err := os.ReadDir(stagingDir)
		if err != nil || len(entries) != 1 || entries[0].Name() != ".gitignore" {
			t.Errorf("staging must be protected before preparing artifacts: %v %v", entries, err)
		}
		ignore, err := os.ReadFile(filepath.Join(stagingDir, ".gitignore"))
		if err != nil || string(ignore) != "*\n" {
			t.Errorf("staging ignore must exclude every file, including itself: %q %v", ignore, err)
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	err := Run(context.Background(), testConfig(server.URL, "npm"), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "npm metadata returned HTTP 500") {
		t.Fatalf("expected preparation failure: %v", err)
	}
	if stagingDir == "" {
		t.Fatal("artifact preparation was not reached")
	}
	if _, err := os.Stat(stagingDir); !os.IsNotExist(err) {
		t.Fatalf("staging directory survived failure: %v", err)
	}
}

func TestDownloadDoesNotForwardCredentialsAcrossOrigins(t *testing.T) {
	var untrustedRequests atomic.Int32
	untrusted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		untrustedRequests.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-NuGet-ApiKey") != "" {
			t.Error("credentials leaked to another origin")
		}
		_, _ = io.WriteString(w, "artifact")
	}))
	defer untrusted.Close()
	trusted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer source-secret" {
			t.Error("missing trusted registry credentials")
		}
		http.Redirect(w, r, untrusted.URL+"/blob", http.StatusFound)
	}))
	defer trusted.Close()
	m := &migrator{client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	ep := Endpoint{RegistryURL: trusted.URL, Token: "source-secret"}
	for _, raw := range []string{trusted.URL + "/redirect", untrusted.URL + "/direct"} {
		data, status, err := m.get(context.Background(), raw, ep, "bearer", 100)
		if err != nil || status != 200 || string(data) != "artifact" {
			t.Fatalf("download failed: HTTP %d %v", status, err)
		}
	}
	if untrustedRequests.Load() != 2 {
		t.Fatal("missing external downloads")
	}
}

func TestNuGetMigrationUsesServiceResourcesAndAccountLogins(t *testing.T) {
	archive := zipData(t, map[string]string{"Widget.nuspec": `<package><metadata><id>Widget</id><version>1.0.0</version></metadata></package>`, "lib/net8.0/Widget.dll": "fixture"})
	var publishes, logins atomic.Int32
	var base string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveInventory(t, w, r, "nuget", "Widget", []versionInfo{{Name: "1.0.0.0"}}) {
			return
		}
		if r.URL.Path == "/user" {
			token := r.Header.Get("Authorization")
			login := "source-account"
			if token == "Bearer target-secret" {
				login = "target-account"
			} else if token != "Bearer source-secret" {
				t.Error("incorrect user identity token")
			}
			logins.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{"login": login})
			return
		}
		if r.URL.Path == "/source" || r.URL.Path == "/target" {
			owner := strings.TrimPrefix(r.URL.Path, "/")
			assertBasic(t, r, owner+"-account", owner+"-secret")
			_ = json.NewEncoder(w).Encode(map[string]any{"resources": []map[string]string{
				{"@id": base + "/" + owner + "/flat", "@type": "PackageBaseAddress/3.0.0"},
				{"@id": base + "/" + owner + "/publish", "@type": "PackagePublish/2.0.0"},
			}})
			return
		}
		if r.URL.Path == "/source/flat/widget/1.0.0/widget.1.0.0.nupkg" {
			assertBasic(t, r, "source-account", "source-secret")
			_, _ = w.Write(archive)
			return
		}
		if r.URL.Path == "/target/publish" && r.Method == http.MethodPut {
			assertBasic(t, r, "target-account", "target-secret")
			if r.Header.Get("X-NuGet-ApiKey") != "target-secret" {
				t.Error("missing target NuGet API key")
			}
			reader, err := r.MultipartReader()
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			part, err := reader.NextPart()
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			body, _ := io.ReadAll(part)
			if !bytes.Equal(body, archive) {
				t.Error("NuGet archive changed during migration")
			}
			publishes.Add(1)
			w.WriteHeader(201)
			return
		}
		t.Errorf("unexpected NuGet request %s", r.URL.Path)
		w.WriteHeader(500)
	}))
	defer server.Close()
	base = server.URL
	cfg := testConfig(base, "nuget")
	cfg.Source.Username, cfg.Target.Username = "", ""
	if err := Run(context.Background(), cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	if publishes.Load() != 1 || logins.Load() != 2 {
		t.Fatalf("published=%d resolved logins=%d", publishes.Load(), logins.Load())
	}
}

func TestRubyGemsMigrationIncludesAllPlatforms(t *testing.T) {
	archive := gemData(t)
	sum := sha256.Sum256(archive)
	var publishes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveInventory(t, w, r, "rubygems", "widget", []versionInfo{{Name: "1.0.0"}}) {
			return
		}
		if strings.HasPrefix(r.URL.Path, "/source") {
			assertBasic(t, r, "source-user", "source-secret")
		}
		if r.URL.Path == "/source/info/widget" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Path == "/source/api/v1/versions/widget.json" {
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{"number": "1.0.0", "platform": "ruby", "sha": hex.EncodeToString(sum[:])},
				{"number": "1.0.0", "platform": "x86_64-linux", "sha": hex.EncodeToString(sum[:])},
			})
			return
		}
		if r.URL.Path == "/source/gems/widget-1.0.0.gem" || r.URL.Path == "/source/gems/widget-1.0.0-x86_64-linux.gem" {
			_, _ = w.Write(archive)
			return
		}
		if r.URL.Path == "/target/api/v1/gems" && r.Method == http.MethodPost {
			if r.Header.Get("Authorization") != "Bearer target-secret" {
				t.Error("RubyGems target token missing")
			}
			body, _ := io.ReadAll(r.Body)
			if !bytes.Equal(body, archive) {
				t.Error("RubyGems archive changed during migration")
			}
			publishes.Add(1)
			w.WriteHeader(201)
			return
		}
		t.Errorf("unexpected RubyGems request %s", r.URL.Path)
		w.WriteHeader(500)
	}))
	defer server.Close()
	if err := Run(context.Background(), testConfig(server.URL, "rubygems"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if publishes.Load() != 2 {
		t.Fatalf("published %d platform builds", publishes.Load())
	}
}

func TestRubyGemsCompactIndexMigrationWithoutJSONAPI(t *testing.T) {
	archive := gemData(t)
	sum := sha256.Sum256(archive)
	checksum := hex.EncodeToString(sum[:])
	var publishes, downloads, compactRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveInventory(t, w, r, "rubygems", "widget", []versionInfo{{Name: "1.0.0"}, {Name: "2.0.0.pre"}}) {
			return
		}
		if strings.HasPrefix(r.URL.Path, "/source") {
			assertBasic(t, r, "source-user", "source-secret")
		}
		if r.URL.Path == "/source/info/widget" {
			compactRequests.Add(1)
			_, _ = fmt.Fprintf(w, "created_at: 2026-12-09T12:00:00Z\n---\n"+
				"1.0.0 |checksum:%s\n"+
				"1.0.0-x86_64-linux dependency:>= 1.0|checksum:%s,ruby:>= 2.6\n"+
				"1.0.0-java |checksum:%s\n"+
				"2.0.0.pre |checksum:%s\n", checksum, checksum, checksum, checksum)
			return
		}
		switch r.URL.Path {
		case "/source/gems/widget-1.0.0.gem", "/source/gems/widget-1.0.0-x86_64-linux.gem",
			"/source/gems/widget-1.0.0-java.gem", "/source/gems/widget-2.0.0.pre.gem":
			downloads.Add(1)
			_, _ = w.Write(archive)
			return
		case "/target/api/v1/gems":
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer target-secret" {
				t.Error("RubyGems publish did not use target API-key authentication")
			}
			body, _ := io.ReadAll(r.Body)
			if !bytes.Equal(body, archive) {
				t.Error("compact-index migration changed the gem archive")
			}
			publishes.Add(1)
			w.WriteHeader(http.StatusCreated)
			return
		}
		t.Errorf("unexpected request; JSON API must not be required: %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	if err := Run(context.Background(), testConfig(server.URL, "rubygems"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if compactRequests.Load() != 1 || downloads.Load() != 4 || publishes.Load() != 4 {
		t.Fatalf("compact=%d downloaded=%d published=%d", compactRequests.Load(), downloads.Load(), publishes.Load())
	}
}

func TestRubyGemsCompactIndexRejectsCorruptArtifactsBeforePublishing(t *testing.T) {
	archive := gemData(t)
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		if serveInventory(t, w, r, "rubygems", "widget", []versionInfo{{Name: "1.0.0"}}) {
			return
		}
		if r.URL.Path == "/source/info/widget" {
			_, _ = fmt.Fprintf(w, "---\n1.0.0 |checksum:%s\n", strings.Repeat("0", 64))
			return
		}
		if r.URL.Path == "/source/gems/widget-1.0.0.gem" {
			_, _ = w.Write(archive)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	err := Run(context.Background(), testConfig(server.URL, "rubygems"), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected compact-index checksum error, got %v", err)
	}
	if writes.Load() != 0 {
		t.Fatal("corrupt compact-index artifact reached the target")
	}
}

func TestRubyGemsCompactIndexDoesNotMaskAuthenticationOrRateLimitErrors(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path != "/source/info/widget" {
					t.Error("HTTP failure triggered an inappropriate discovery fallback")
				}
				w.WriteHeader(status)
			}))
			defer server.Close()
			m := &migrator{cfg: testConfig(server.URL, "rubygems"), client: server.Client()}
			_, err := m.gemVersions(context.Background(), inventoryEntry{pkg: packageInfo{Name: "widget"}, source: server.URL + "/source"})
			if err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) || requests.Load() != 1 {
				t.Fatalf("status %d: unexpected error/count: %v / %d", status, err, requests.Load())
			}
		})
	}
}

func TestGemCompactInfoParser(t *testing.T) {
	checksum := strings.Repeat("a", 64)
	data := "opaque: metadata\r\n---\r\n1.0.0-x86_64-linux |checksum:" + strings.Repeat("b", 64) +
		"\r\n1.0.0-x86_64-linux dep:>= 1&< 2|checksum:" + checksum + ",created_at:2026-12-09T12:00:00Z\r\n"
	versions, err := parseGemCompactInfo([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 || versions[0].Number != "1.0.0" || versions[0].Platform != "x86_64-linux" || versions[0].SHA != checksum {
		t.Fatal("compact-index parser did not preserve the latest full platform variant")
	}
	for _, bad := range []string{
		"1.0.0 |checksum:" + checksum,
		"---\n1.0.0\n",
		"---\n1.0.0 dependency:>= 1\n",
		"---\n1.0.0- |checksum:" + checksum,
		"---\n1.0.0 |checksum:not-a-sha256\n",
	} {
		if _, err := parseGemCompactInfo([]byte(bad)); err == nil {
			t.Errorf("accepted malformed compact index %q", bad)
		}
	}
}

func TestMavenMigrationPreservesPOMAndMergesMetadata(t *testing.T) {
	pom := `<project><groupId>com.example</groupId><artifactId>widget</artifactId><version>1.0.0</version></project>`
	archive := zipData(t, map[string]string{"META-INF/MANIFEST.MF": "Manifest-Version: 1.0"})
	var publishes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveInventory(t, w, r, "maven", "com.example.widget", []versionInfo{{Name: "1.0.0"}}) {
			return
		}
		owner := "source"
		if strings.HasPrefix(r.URL.Path, "/target") {
			owner = "target"
		}
		assertBasic(t, r, owner+"-user", owner+"-secret")
		if r.Method == http.MethodPut {
			publishes.Add(1)
			body, _ := io.ReadAll(r.Body)
			switch r.URL.Path {
			case "/target/com/example/widget/1.0.0/widget-1.0.0.pom":
				if string(body) != pom {
					t.Error("Maven POM changed during migration")
				}
			case "/target/com/example/widget/maven-metadata.xml":
				var metadata mavenMetadata
				if xml.Unmarshal(body, &metadata) != nil || strings.Join(metadata.Versioning.Versions.Values, ",") != "0.9.0,1.0.0" {
					t.Error("Maven target metadata lost existing versions")
				}
			}
			w.WriteHeader(201)
			return
		}
		switch r.URL.Path {
		case "/source/com/example/widget/1.0.0/widget-1.0.0.pom":
			_, _ = io.WriteString(w, pom)
		case "/source/com/example/widget/1.0.0/widget-1.0.0.jar":
			_, _ = w.Write(archive)
		case "/source/com/example/widget/maven-metadata.xml":
			_, _ = io.WriteString(w, `<metadata><groupId>com.example</groupId><artifactId>widget</artifactId><versioning><latest>1.0.0</latest><versions><version>1.0.0</version></versions></versioning></metadata>`)
		case "/target/com/example/widget/maven-metadata.xml":
			_, _ = io.WriteString(w, `<metadata><groupId>com.example</groupId><artifactId>widget</artifactId><versioning><versions><version>0.9.0</version></versions></versioning></metadata>`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	if err := Run(context.Background(), testConfig(server.URL, "maven"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if publishes.Load() != 12 {
		t.Fatalf("published %d Maven resources, want POM/JAR/metadata and checksums", publishes.Load())
	}
}

func TestMavenUploadErrorsIdentifyFailedResource(t *testing.T) {
	pom := `<project><groupId>com.example</groupId><artifactId>widget</artifactId><version>1.0.0</version></project>`
	archive := zipData(t, map[string]string{"META-INF/MANIFEST.MF": "Manifest-Version: 1.0"})
	for _, path := range []string{
		"/com/example/widget/1.0.0/widget-1.0.0.pom",
		"/com/example/widget/1.0.0/widget-1.0.0.pom.sha256",
		"/com/example/widget/1.0.0/widget-1.0.0.jar",
		"/com/example/widget/maven-metadata.xml.md5",
	} {
		t.Run(path, func(t *testing.T) {
			var writes []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveInventory(t, w, r, "maven", "com.example.widget", []versionInfo{{Name: "1.0.0"}}) {
					return
				}
				if r.Method == http.MethodPut {
					writes = append(writes, strings.TrimPrefix(r.URL.Path, "/target/private"))
					if writes[len(writes)-1] == path {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = io.WriteString(w, "target-secret remote diagnostic")
						return
					}
					w.WriteHeader(http.StatusCreated)
					return
				}
				switch r.URL.Path {
				case "/source/com/example/widget/1.0.0/widget-1.0.0.pom":
					_, _ = io.WriteString(w, pom)
				case "/source/com/example/widget/1.0.0/widget-1.0.0.jar":
					_, _ = w.Write(archive)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			cfg := testConfig(server.URL, "maven")
			cfg.Target.RegistryURL = server.URL + "/target/private"
			err := Run(context.Background(), cfg, io.Discard)
			if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "HTTP 500") ||
				!strings.Contains(err.Error(), "earlier target writes may have succeeded") {
				t.Fatalf("missing Maven recovery context: %v", err)
			}
			if strings.Contains(err.Error(), "target-secret") || strings.Contains(err.Error(), server.URL) || strings.Contains(err.Error(), "/target/private") {
				t.Fatalf("error exposed target registry or credential: %v", err)
			}
			if len(writes) == 0 || writes[len(writes)-1] != path {
				t.Fatalf("migration did not stop on failed resource: %v", writes)
			}
		})
	}
}

func TestContainerUsesPrivateSeparateAuthfilesAndCopiesTags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake skopeo executable uses a Unix shell")
	}
	dir := localDir(t)
	script := filepath.Join(dir, "skopeo")
	log := filepath.Join(dir, "args")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$GH_PACKAGES_TEST_ARGS\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_PACKAGES_TEST_ARGS", log)
	digest := "sha256:" + strings.Repeat("a", 64)
	version := versionInfo{Name: digest}
	version.Metadata.Container.Tags = []string{"latest", "1.0"}
	m := &migrator{cfg: testConfig("https://api.example.com", "container"), dir: dir}
	ops, err := m.prepareContainer(inventoryEntry{
		pkg: packageInfo{Name: "widget"}, versions: []versionInfo{version},
		source: "https://source.registry.example/source", target: "https://target.registry.example/target",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 2 {
		t.Fatalf("prepared %d container copies", len(ops))
	}
	credentials, err := filepath.Glob(filepath.Join(dir, "artifact-*"))
	if err != nil || len(credentials) != 2 {
		t.Fatalf("authfiles missing: %v", err)
	}
	for _, file := range credentials {
		info, _ := os.Stat(file)
		if info.Mode().Perm() != 0600 {
			t.Error("credential file is not private")
		}
		data, _ := os.ReadFile(file)
		var authfile struct {
			Auths map[string]struct{ Auth string } `json:"auths"`
		}
		if json.Unmarshal(data, &authfile) != nil || len(authfile.Auths) != 1 {
			t.Error("invalid authfile")
		}
		for host, record := range authfile.Auths {
			credential, _ := base64.StdEncoding.DecodeString(record.Auth)
			expected := "source-user:source-secret"
			if host == "target.registry.example" {
				expected = "target-user:target-secret"
			}
			if string(credential) != expected {
				t.Error("authfile account or credential is incorrect")
			}
		}
	}
	for _, op := range ops {
		if err := op.apply(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	args, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(args, []byte("source-secret")) || bytes.Contains(args, []byte("target-secret")) {
		t.Error("subprocess arguments exposed credentials")
	}
	if strings.Count(string(args), "--all") != 2 || !bytes.Contains(args, []byte("/target/widget:latest")) || !bytes.Contains(args, []byte("/target/widget:1.0")) {
		t.Error("container copies did not preserve all manifests and tags")
	}
}

func TestCanceledInventory(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cfg := testConfig("http://127.0.0.1:1", "npm")
	err := Run(ctx, cfg, io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestIncompleteMigrationRequiresExplicitOptIn(t *testing.T) {
	for _, kind := range []string{"maven", "nuget"} {
		t.Run(kind, func(t *testing.T) {
			var registryRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveInventory(t, w, r, kind, "widget", []versionInfo{{Name: "1.0.0"}}) {
					return
				}
				registryRequests.Add(1)
				w.WriteHeader(500)
			}))
			defer server.Close()
			cfg := testConfig(server.URL, kind)
			cfg.AllowIncomplete = false
			var output bytes.Buffer
			err := Run(context.Background(), cfg, &output)
			if err == nil || !strings.Contains(err.Error(), "--allow-incomplete") {
				t.Fatalf("missing incomplete-fidelity error: %v", err)
			}
			if registryRequests.Load() != 0 {
				t.Fatal("registry was contacted before fidelity opt-in")
			}
			if !strings.Contains(output.String(), "listing/unlisted") || !strings.Contains(output.String(), "custom classifiers") {
				t.Fatal("limitations were not reported before failure")
			}
		})
	}
}

func TestMavenRejectsSnapshotsBeforeRegistryWrites(t *testing.T) {
	for _, version := range []string{"1.0-SNAPSHOT", "1.0-20261209.120000-3"} {
		t.Run(version, func(t *testing.T) {
			m := &migrator{}
			_, err := m.prepareMaven(context.Background(), inventoryEntry{
				pkg: packageInfo{Name: "com.example.widget"}, versions: []versionInfo{{Name: version}},
			})
			if err == nil || !strings.Contains(err.Error(), "snapshots") {
				t.Fatalf("expected snapshot preflight error, got %v", err)
			}
		})
	}
}

func TestMavenDottedArtifactIDUsesVerifiedPOM(t *testing.T) {
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		assertBasic(t, r, "source-user", "source-secret")
		if r.URL.Path == "/source/com/example/widget/core/1.0/widget.core-1.0.pom" {
			t.Error("group and artifact path must not be conflated")
		}
		if r.URL.Path == "/source/com/example/widget.core/1.0/widget.core-1.0.pom" {
			_, _ = io.WriteString(w, `<project><parent><groupId>com.example</groupId><version>1.0</version></parent><artifactId>widget.core</artifactId><packaging>pom</packaging></project>`)
			return
		}
		w.WriteHeader(404)
	}))
	defer server.Close()
	m := &migrator{cfg: testConfig(server.URL, "maven"), client: server.Client()}
	pom, _, err := m.findPOM(context.Background(), inventoryEntry{
		pkg: packageInfo{Name: "com.example.widget.core"}, source: server.URL + "/source",
	}, "1.0")
	if err != nil {
		t.Fatal(err)
	}
	if pom.GroupID != "com.example" || pom.ArtifactID != "widget.core" || probes.Load() != 2 {
		t.Fatalf("incorrect dotted artifact resolution: %s:%s, probes %d", pom.GroupID, pom.ArtifactID, probes.Load())
	}
}

func TestRegistryURLDefaultsAndTemplates(t *testing.T) {
	pkg := packageInfo{Name: "widget"}
	pkg.Repository.Name = "linked-repo"
	for _, test := range []struct {
		kind string
		want string
	}{
		{"container", "https://ghcr.io/target"},
		{"npm", "https://npm.pkg.github.com"},
		{"maven", "https://maven.pkg.github.com/target/linked-repo"},
		{"nuget", "https://nuget.pkg.github.com/target/index.json"},
		{"rubygems", "https://rubygems.pkg.github.com/target"},
	} {
		pkg.PackageType = test.kind
		ep := Endpoint{Owner: "TaRgEt"}
		got, err := registryURL(ep, pkg)
		if err != nil || got != test.want {
			t.Fatalf("%s registry default %q, want %q (%v)", test.kind, got, test.want, err)
		}
		if ep.Owner != "TaRgEt" {
			t.Fatal("registry expansion changed the API owner")
		}
		if test.kind == "container" {
			if _, _, err := containerLocation(got); err != nil {
				t.Fatalf("inferred container registry is unusable: %v", err)
			}
		}
		got, err = registryURL(Endpoint{Owner: "TaRgEt", RegistryURL: "https://custom.example/{type}/{owner}/{repository}/"}, pkg)
		want := "https://custom.example/" + test.kind + "/TaRgEt/linked-repo"
		if err != nil || got != want {
			t.Fatalf("registry expansion %q, want %q (%v)", got, want, err)
		}
		got, err = registryURL(Endpoint{Owner: "TaRgEt", RegistryURL: "https://custom.example/Explicit/Repo"}, pkg)
		if err != nil || got != "https://custom.example/Explicit/Repo" {
			t.Fatalf("literal registry override changed: %q (%v)", got, err)
		}
	}
}

func TestManagedAccountLogins(t *testing.T) {
	for _, login := range []string{"mona-cat", "mona-cat_octo", "octo_admin", "Mona-Cat_OCTO", "", "../user", "user:password", "user\n", "_octo"} {
		t.Run(fmt.Sprintf("%q", login), func(t *testing.T) {
			wantValid := login == "mona-cat" || login == "mona-cat_octo" || login == "octo_admin" || login == "Mona-Cat_OCTO"
			for _, target := range []bool{false, true} {
				cfg := testConfig("https://api.github.com", "nuget")
				ep := &cfg.Source
				if target {
					ep = &cfg.Target
				}
				ep.Username = login
				err := validateConfig(&cfg)
				if (err == nil) != (wantValid || login == "") {
					t.Fatalf("explicit username %q: %v", login, err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/user" {
					t.Errorf("unexpected identity request: %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"login": login})
			}))
			defer server.Close()
			m := &migrator{client: server.Client()}
			ep := Endpoint{APIURL: server.URL}
			err := m.resolveUsername(context.Background(), &ep)
			if (err == nil) != wantValid {
				t.Fatalf("resolved username %q: %v", login, err)
			}
			if wantValid && ep.Username != login {
				t.Fatalf("resolved login changed: %q", ep.Username)
			}
		})
	}
}

func TestContainerUntaggedDigestAndCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake skopeo executable uses a Unix shell")
	}
	dir := localDir(t)
	log := filepath.Join(dir, "args")
	if err := os.WriteFile(filepath.Join(dir, "skopeo"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$GH_PACKAGES_TEST_ARGS\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_PACKAGES_TEST_ARGS", log)
	digest := "sha256:" + strings.Repeat("b", 64)
	m := &migrator{cfg: testConfig("https://api.example.com", "container"), dir: dir}
	ops, err := m.prepareContainer(inventoryEntry{
		pkg: packageInfo{Name: "widget"}, versions: []versionInfo{{Name: digest}},
		source: "https://source.example/source", target: "https://target.example/target",
	})
	if err != nil || len(ops) != 1 {
		t.Fatalf("untagged digest preparation failed: %v", err)
	}
	if err := ops[0].apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(log)
	if err != nil || !bytes.Contains(args, []byte("docker://target.example/target/widget@"+digest)) {
		t.Fatalf("untagged digest was not retained: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ops[0].apply(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("container process did not honor cancellation: %v", err)
	}
}

func TestNPMChecksumMismatch(t *testing.T) {
	err := verifyNPM([]byte("tampered"), strings.Repeat("0", 40), "")
	if err == nil {
		t.Fatal("accepted corrupt npm tarball")
	}
}

func TestNPMIntegrityUsesStrongestSupportedAlgorithm(t *testing.T) {
	data := []byte("artifact")
	sha1Sum := sha1.Sum(data)
	sha256Sum := sha256.Sum256(data)
	sha512Sum := sha512.Sum512(data)
	weak := "sha1-" + base64.StdEncoding.EncodeToString(sha1Sum[:])
	medium := "sha256-" + base64.StdEncoding.EncodeToString(sha256Sum[:])
	strong := "sha512-" + base64.StdEncoding.EncodeToString(sha512Sum[:])
	for _, test := range []struct {
		name      string
		integrity string
		wantValid bool
	}{
		{"sha1 only", weak, true},
		{"sha256 only", medium, true},
		{"sha512 only", strong, true},
		{"weaker match first", weak + " sha512-AA==", false},
		{"weaker match last", "sha512-AA== " + weak, false},
		{"sha256 cannot override sha512", medium + " sha512-AA==", false},
		{"sha1 cannot override sha256", weak + " sha256-AA==", false},
		{"stronger match", "sha1-AA== " + strong, true},
		{"same algorithm alternatives", "sha512-AA== " + strong, true},
		{"matching alternative first", strong + " sha512-AA==", true},
		{"malformed stronger digest", weak + " sha512-!", false},
		{"unsupported only", "unknown-AA==", false},
		{"unsupported ignored", "unknown-AA== " + medium, true},
		{"empty entries", " \t ", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, shasum := range []string{"", hex.EncodeToString(sha1Sum[:])} {
				err := verifyNPM(data, shasum, test.integrity)
				if (err == nil) != test.wantValid {
					t.Fatalf("integrity verification with shasum %q: %v", shasum, err)
				}
			}
		})
	}
}

func TestRunRejectsMissingNamesAndRedactsErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "[]") }))
	defer server.Close()
	cfg := testConfig(server.URL, "npm")
	cfg.Names = []string{cfg.Source.Token}
	err := Run(context.Background(), cfg, io.Discard)
	if err == nil || strings.Contains(err.Error(), cfg.Source.Token) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("error was not redacted: %v", err)
	}
}

func TestUnsafeNuGetPublishResourceRejected(t *testing.T) {
	_, err := resolveResource("https://trusted.example/index.json", "https://untrusted.example/publish")
	if err == nil {
		t.Fatal("accepted cross-origin authenticated publish resource")
	}
}

func TestSameOriginDefaultPorts(t *testing.T) {
	for _, test := range []struct {
		a, b string
		same bool
	}{
		{"https://registry.example/repo", "https://REGISTRY.example:443/other", true},
		{"http://localhost:80/a", "http://LOCALHOST/b", true},
		{"https://[::1]:443/a", "https://[::1]/b", true},
		{"https://registry.example:444/a", "https://registry.example/b", false},
		{"https://registry.example/a", "http://registry.example:443/b", false},
		{"https://registry.example/a", "https://other.example:443/b", false},
		{"https://registry.example:444/a", "https://registry.example:444/b", true},
		{"not-a-url", "not-a-url", false},
	} {
		if got := sameOrigin(test.a, test.b); got != test.same {
			t.Errorf("sameOrigin(%q, %q) = %v, want %v", test.a, test.b, got, test.same)
		}
		if got := sameOrigin(test.b, test.a); got != test.same {
			t.Errorf("sameOrigin(%q, %q) = %v, want %v", test.b, test.a, got, test.same)
		}
	}
	for _, resource := range []string{"https://registry.example/publish", "https://registry.example:443/download"} {
		if _, err := resolveResource("https://registry.example:443/index.json", resource); err != nil {
			t.Errorf("same-origin NuGet resource %q rejected: %v", resource, err)
		}
	}
	if _, err := resolveResource("https://registry.example:443/index.json", "https://registry.example:444/publish"); err == nil {
		t.Error("accepted a different-port NuGet resource")
	}
}

func TestInventoryRejectsIdenticalRegistryDefaultPort(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveInventory(t, w, r, "maven", "widget", []versionInfo{{Name: "1.0.0"}})
	}))
	defer server.Close()
	cfg := testConfig(server.URL, "maven")
	cfg.Source.RegistryURL = "https://maven.pkg.github.com:443/org/repo"
	cfg.Target.RegistryURL = "https://maven.pkg.github.com/org/repo"
	if err := Run(context.Background(), cfg, io.Discard); err == nil || !strings.Contains(err.Error(), "registry locations are identical") {
		t.Fatalf("identical Maven source and target were not rejected: %v", err)
	}
}

func TestInventoryRejectsNormalizedContainerSelfCopy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveInventory(t, w, r, "container", "widget", []versionInfo{{Name: "sha256:" + strings.Repeat("a", 64)}})
	}))
	defer server.Close()
	for _, target := range []string{
		"https://ghcr.io//acme",
		"https://ghcr.io///acme///",
		"https://ghcr.io:443/%61cme",
	} {
		for _, apply := range []bool{false, true} {
			cfg := testConfig(server.URL, "container")
			cfg.Apply = apply
			cfg.Source.RegistryURL = "https://ghcr.io/acme"
			cfg.Target.RegistryURL = target
			err := Run(context.Background(), cfg, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "registry locations are identical") {
				t.Fatalf("self-copy to %q (apply=%v) was not rejected: %v", target, apply, err)
			}
		}
	}
	for _, target := range []string{"https://ghcr.io/other", "https://other.example/acme", "https://ghcr.io:444/acme"} {
		cfg := testConfig(server.URL, "container")
		cfg.Apply = false
		cfg.Source.RegistryURL = "https://ghcr.io/acme"
		cfg.Target.RegistryURL = target
		if err := Run(context.Background(), cfg, io.Discard); err != nil {
			t.Fatalf("distinct container destination %q rejected: %v", target, err)
		}
	}
}

func TestPublishErrorsDoNotExposeRemoteResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "target-secret remote diagnostic")
	}))
	defer server.Close()
	dir := localDir(t)
	m := &migrator{cfg: testConfig(server.URL, "npm"), client: server.Client(), dir: dir}
	file, err := m.stage([]byte("artifact"))
	if err != nil {
		t.Fatal(err)
	}
	op := m.upload(http.MethodPut, server.URL, file, "application/octet-stream", "bearer", nil)
	err = op.apply(context.Background())
	if err == nil || strings.Contains(err.Error(), "target-secret") || !strings.Contains(err.Error(), "401") {
		t.Fatalf("unexpected publish error: %v", err)
	}
}
