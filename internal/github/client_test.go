package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAPIURLs(t *testing.T) {
	tests := []struct{ host, api, rest, graphql string }{
		{"github.com", "", "https://api.github.com", "https://api.github.com/graphql"},
		{"GitHub.COM", "", "https://api.github.com", "https://api.github.com/graphql"},
		{"example.ghe.com", "", "https://api.example.ghe.com", "https://api.example.ghe.com/graphql"},
		{"Acme.GHE.COM", "", "https://api.Acme.GHE.COM", "https://api.Acme.GHE.COM/graphql"},
		{"git.example.com", "", "https://git.example.com/api/v3", "https://git.example.com/api/graphql"},
		{"Git.Example.COM", "", "https://Git.Example.COM/api/v3", "https://Git.Example.COM/api/graphql"},
		{"", "https://custom.example/api/v3/", "https://custom.example/api/v3", "https://custom.example/api/graphql"},
		{"GitHub.COM", "https://Custom.Example/api/v3/", "https://Custom.Example/api/v3", "https://Custom.Example/api/graphql"},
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

func TestHTTP200RateLimitRetriesQueriesOnly(t *testing.T) {
	for _, tt := range []struct {
		name          string
		query         string
		response      string
		retryResponse string
		remaining     string
		wantCalls     int
		wantErr       bool
		wantMessage   string
	}{
		{
			name:          "query rate limit error",
			query:         "query { viewer { login } }",
			response:      `{"errors":[{"type":"RATE_LIMITED","message":"rate limited"}]}`,
			retryResponse: `{"data":{"ok":true}}`,
			wantCalls:     2,
		},
		{
			name:        "persistent rate limit exhausts retries",
			query:       "query { viewer { login } }",
			response:    `{"data":{"ok":true},"errors":[{"type":"RATE_LIMITED","message":"rate limited"}]}`,
			wantCalls:   3,
			wantErr:     true,
			wantMessage: "GraphQL: rate limited",
		},
		{
			name:        "non-rate-limit error is not retried",
			query:       "query { viewer { login } }",
			response:    `{"data":{"ok":true},"errors":[{"type":"FORBIDDEN","message":"not RATE_LIMITED"}]}`,
			wantCalls:   1,
			wantErr:     true,
			wantMessage: "GraphQL: not RATE_LIMITED",
		},
		{
			name:      "mutation rate limit error",
			query:     "mutation { createProjectV2 { projectV2 { id } } }",
			response:  `{"errors":[{"type":"RATE_LIMITED","message":"rate limited"}]}`,
			wantCalls: 1,
			wantErr:   true,
		},
		{
			name:      "successful query with zero remaining",
			query:     "query { viewer { login } }",
			response:  `{"data":{"ok":true}}`,
			remaining: "0",
			wantCalls: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Retry-After", "0")
				if tt.remaining != "" {
					w.Header().Set("X-RateLimit-Remaining", tt.remaining)
				}
				response := tt.response
				if calls > 1 && tt.retryResponse != "" {
					response = tt.retryResponse
				}
				fmt.Fprint(w, response)
			}))
			defer s.Close()

			var data map[string]any
			err := New(s.URL, "token").Do(context.Background(), tt.query, nil, &data)
			if calls != tt.wantCalls || (err != nil) != tt.wantErr {
				t.Fatalf("Do() calls = %d, err = %v; want calls %d, error %v", calls, err, tt.wantCalls, tt.wantErr)
			}
			if tt.wantMessage != "" && (err == nil || err.Error() != tt.wantMessage) {
				t.Fatalf("Do() error = %v; want %q", err, tt.wantMessage)
			}
			if tt.name == "successful query with zero remaining" && data["ok"] != true {
				t.Fatalf("successful response data = %#v", data)
			}
			if tt.wantErr && len(data) != 0 {
				t.Fatalf("partial data returned on error: %#v", data)
			}
		})
	}
}

func TestHTTP200RateLimitResetBeyondMaximumWait(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(2*time.Minute).Unix(), 10))
		fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMITED","message":"rate limited"}]}`)
	}))
	defer s.Close()

	var data any
	err := New(s.URL, "token").Do(context.Background(), "query { viewer { id } }", nil, &data)
	if calls != 1 || err == nil || !strings.Contains(err.Error(), "retry after the rate limit resets") {
		t.Fatalf("Do() calls = %d, err = %v; want one call and reset error", calls, err)
	}
}

func TestHTTP200RateLimitWaitCancellation(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Retry-After", "10")
		fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMITED","message":"rate limited"}]}`)
	}))
	defer s.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var data any
	err := New(s.URL, "token").Do(ctx, "query { viewer { id } }", nil, &data)
	if calls != 1 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Do() calls = %d, err = %v; want one call and deadline exceeded", calls, err)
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
