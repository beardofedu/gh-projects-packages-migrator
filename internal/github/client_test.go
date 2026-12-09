package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAPIURLs(t *testing.T) {
	tests := []struct{ host, api, rest, graphql string }{
		{"github.com", "", "https://api.github.com", "https://api.github.com/graphql"},
		{"example.ghe.com", "", "https://api.example.ghe.com", "https://api.example.ghe.com/graphql"},
		{"git.example.com", "", "https://git.example.com/api/v3", "https://git.example.com/api/graphql"},
		{"", "https://custom.example/api/v3/", "https://custom.example/api/v3", "https://custom.example/api/graphql"},
	}
	for _, tt := range tests {
		t.Run(tt.host+tt.api, func(t *testing.T) {
			rest, graphql, err := APIURLs(tt.host, tt.api)
			if err != nil || rest != tt.rest || graphql != tt.graphql {
				t.Fatalf("got %q %q %v", rest, graphql, err)
			}
		})
	}
	for _, endpoint := range []string{"http://example.com", "https://user:pass@example.com", "https://example.com?token=secret", "file:///tmp/api"} {
		if _, _, err := APIURLs("", endpoint); err == nil {
			t.Errorf("accepted unsafe URL %q", endpoint)
		}
	}
}

func TestRateLimitQueriesButNeverRetryMutations(t *testing.T) {
	for _, mutation := range []bool{false, true} {
		t.Run(fmt.Sprint(mutation), func(t *testing.T) {
			calls := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Header.Get("Authorization") != "Bearer test-secret" {
					t.Error("missing authentication")
				}
				if calls == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(429)
					return
				}
				fmt.Fprint(w, `{"data":{"ok":true}}`)
			}))
			defer s.Close()
			q := "query { viewer { login } }"
			if mutation {
				q = "mutation { createProjectV2 { projectV2 { id } } }"
			}
			var data map[string]any
			err := New(s.URL, "test-secret").Do(context.Background(), q, nil, &data)
			if mutation && (err == nil || calls != 1) {
				t.Fatalf("mutation must not retry: %d %v", calls, err)
			}
			if !mutation && (err != nil || calls != 2 || data["ok"] != true) {
				t.Fatalf("query retry failed: %d %v", calls, err)
			}
		})
	}
}

func TestPartialErrorsRedactToken(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"ok":true},"errors":[{"message":"denied test-secret"}]}`)
	}))
	defer s.Close()
	var data any
	err := New(s.URL, "test-secret").Do(context.Background(), "query { viewer { id } }", nil, &data)
	if err == nil || strings.Contains(err.Error(), "test-secret") {
		t.Fatalf("expected redacted partial-data error: %v", err)
	}
}

func TestDoesNotFollowRedirects(t *testing.T) {
	hit := false
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer dest.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	var data any
	err := New(source.URL, "secret").Do(context.Background(), "query { viewer { id } }", nil, &data)
	if err == nil || hit {
		t.Fatal("redirect followed")
	}
}
