// Package github provides a small, bounded GraphQL client for migration.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Client struct {
	URL   string
	Token string
	HTTP  *http.Client
}

// APIURLs accepts a hostname or an explicit REST API root.
func APIURLs(host, api string) (rest, graphql string, err error) {
	if api == "" {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "https://"), "/")
		if host == "" {
			host = "github.com"
		}
		switch {
		case host == "github.com":
			api = "https://api.github.com"
		case strings.HasSuffix(host, ".ghe.com"):
			api = "https://api." + host
		default:
			api = "https://" + host + "/api/v3"
		}
	}
	u, err := url.Parse(strings.TrimRight(api, "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", fmt.Errorf("invalid API URL")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())) {
		return "", "", fmt.Errorf("API URL must use HTTPS (HTTP is allowed only on loopback)")
	}
	rest = u.String()
	if strings.HasSuffix(u.Path, "/api/v3") {
		u.Path = strings.TrimSuffix(u.Path, "/api/v3") + "/api/graphql"
	} else {
		u.Path = strings.TrimRight(u.Path, "/") + "/graphql"
	}
	return rest, u.String(), nil
}

func New(endpoint, token string) *Client {
	return &Client{
		URL: endpoint, Token: token,
		HTTP: &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

func (c *Client) Do(ctx context.Context, query string, variables any, result any) error {
	if c.Token == "" {
		return fmt.Errorf("authentication token is required")
	}
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return err
	}
	mutation := strings.HasPrefix(strings.TrimSpace(query), "mutation")
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("invalid GraphQL endpoint")
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "gh-projects-packages-migrator")
		resp, err := c.HTTP.Do(req)
		if err != nil {
			// A mutation may have succeeded even when its response was lost.
			return fmt.Errorf("GraphQL transport failure (mutations are never retried): %s", c.redact(err.Error()))
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("reading GraphQL response: %w", readErr)
		}
		if !mutation && attempt < 2 && (resp.StatusCode == 429 || (resp.StatusCode == 403 && (resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0"))) {
			delay := time.Second
			if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
				delay = time.Duration(seconds) * time.Second
			} else if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				delay = time.Until(time.Unix(reset, 0)) + time.Second
			}
			if delay > time.Minute {
				return fmt.Errorf("GitHub rate limit exceeded; retry after the rate limit resets")
			}
			if delay < 0 {
				delay = time.Second
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
				continue
			}
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("GraphQL HTTP %d (check endpoint, permissions, and rate limits)", resp.StatusCode)
		}
		var envelope struct {
			Data   json.RawMessage `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return fmt.Errorf("invalid GraphQL response: %w", err)
		}
		if len(envelope.Errors) > 0 {
			return fmt.Errorf("GraphQL: %s", c.redact(envelope.Errors[0].Message))
		}
		if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
			return fmt.Errorf("GraphQL returned no data")
		}
		return json.Unmarshal(envelope.Data, result)
	}
}

func (c *Client) redact(s string) string {
	return strings.ReplaceAll(s, c.Token, "[REDACTED]")
}
