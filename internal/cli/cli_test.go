package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/beardofedu/gh-projects-packages-migrator/internal/projects"
)

func TestHelpAndUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"--help"}, {"projects", "export", "--help"}, {"packages", "migrate", "--help"}} {
		var out, errOut bytes.Buffer
		if err := Run(context.Background(), args, &out, &errOut); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if out.Len()+errOut.Len() == 0 {
			t.Fatal("no help printed")
		}
	}
	for _, args := range [][]string{{"wat"}, {"projects", "delete"}, {"projects", "export"}, {"projects", "import"}, {"packages", "migrate", "unexpected"}} {
		if err := Run(context.Background(), args, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestArchivePrivateAndNeverOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "project.json")
	a := projects.Archive{Version: 1, Project: projects.Project{Title: "Private"}}
	if err := writeArchive(path, a); err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && stat.Mode().Perm() != 0600 {
		t.Fatalf("archive not private: %v %v", stat, err)
	}
	if err := writeArchive(path, a); err == nil {
		t.Fatal("overwrote archive")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	loaded, err := projects.Read(f)
	if err != nil || loaded.Project.Title != "Private" {
		t.Fatalf("archive roundtrip: %v", err)
	}
}

func TestTokensAreIndependent(t *testing.T) {
	t.Setenv("GH_SOURCE_TOKEN", "source-secret")
	t.Setenv("GH_TARGET_TOKEN", "target-secret")
	for _, prefix := range []string{"source", "target"} {
		e := endpointFlags{owner: "org", host: "github.com", tokenEnv: "GH_" + strings.ToUpper(prefix) + "_TOKEN"}
		c, _, err := e.client(context.Background())
		if err != nil || c.Token != prefix+"-secret" {
			t.Fatalf("%s token: %v", prefix, err)
		}
	}
}

func TestProjectExportImportCommands(t *testing.T) {
	t.Setenv("GH_SOURCE_TOKEN", "source-secret")
	t.Setenv("GH_TARGET_TOKEN", "target-secret")
	var sourceCalls, targetCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/graphql" {
			t.Errorf("incorrect GraphQL route: %s", r.URL.Path)
		}
		var request struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if strings.HasPrefix(request.Query, "mutation") {
			t.Error("default CLI dry run must not mutate")
		}
		switch r.Header.Get("Authorization") {
		case "Bearer source-secret":
			sourceCalls++
			switch {
			case strings.Contains(request.Query, "owner:organization"):
				fmt.Fprint(w, `{"data":{"owner":{"projectV2":{"id":"project","title":"CLI roadmap"}}}}`)
			case strings.Contains(request.Query, "fields(first:"):
				fmt.Fprint(w, `{"data":{"node":{"fields":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}`)
			default:
				fmt.Fprint(w, `{"data":{"node":{"items":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}`)
			}
		case "Bearer target-secret":
			targetCalls++
			fmt.Fprint(w, `{"data":{"owner":{"id":"target-org"}}}`)
		default:
			t.Error("endpoint used the wrong token")
			w.WriteHeader(401)
		}
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "project.json")
	var out bytes.Buffer
	if err := Run(context.Background(), []string{
		"projects", "export", "--source-api-url", server.URL + "/api/v3",
		"--source-owner", "old-org", "--project", "7", "--output", path,
	}, &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), []string{
		"projects", "import", "--target-api-url", server.URL + "/api/v3",
		"--target-owner", "new-org", "--input", path,
	}, &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if sourceCalls != 3 || targetCalls != 1 || !strings.Contains(out.String(), "Dry run: no changes made") {
		t.Fatalf("unexpected command behavior: source=%d target=%d output=%s", sourceCalls, targetCalls, out.String())
	}
}
