package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("secret response error") }

func TestHealthyResponses(t *testing.T) {
	for _, tt := range []struct {
		name   string
		body   string
		status int
		length int64
		want   bool
	}{
		{"ok", `{"status":"ok"}`, 200, -1, true},
		{"extra fields", `{"status":"ok","version":1}`, 200, -1, true},
		{"limit", `{"status":"ok"}` + strings.Repeat(" ", maxBodyBytes-15), 200, -1, true},
		{"over limit streamed", `{"status":"ok"}` + strings.Repeat(" ", maxBodyBytes), 200, -1, false},
		{"over limit declared", `{"status":"ok"}`, 200, maxBodyBytes + 1, false},
		{"wrong status", `{"status":"ok"}`, 503, -1, false},
		{"redirect", `{"status":"ok"}`, 302, -1, false},
		{"invalid json", `{`, 200, -1, false},
		{"array", `[{"status":"ok"}]`, 200, -1, false},
		{"null", `null`, 200, -1, false},
		{"missing", `{}`, 200, -1, false},
		{"bad status", `{"status":true}`, 200, -1, false},
		{"unhealthy", `{"status":"failed"}`, 200, -1, false},
		{"trailing json", `{"status":"ok"}{}`, 200, -1, false},
		{"invalid utf8", "{\"status\":\"ok\",\"extra\":\"\xff\"}", 200, -1, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != "http://127.0.0.1:8090/healthz" {
					t.Fatalf("unexpected target %s", r.URL)
				}
				return &http.Response{StatusCode: tt.status, ContentLength: tt.length, Body: io.NopCloser(strings.NewReader(tt.body)), Header: make(http.Header)}, nil
			})}
			if got := healthy(client, 8090); got != tt.want {
				t.Fatalf("healthy = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHealthyErrors(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("secret connection error") })}
	if healthy(client, 8090) || healthy(client, 0) || healthy(client, 65536) {
		t.Fatal("accepted invalid port or connection failure")
	}
	client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, ContentLength: -1, Body: io.NopCloser(brokenReader{})}, nil
	})
	if healthy(client, 8090) {
		t.Fatal("accepted body read failure")
	}
}

func serverPort(t *testing.T, server *httptest.Server) string {
	t.Helper()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func probeEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ILNMORS_MCP_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("ILNMORS_MCP_UI_PORT", "")
}

func TestRunEnvironmentAndUI(t *testing.T) {
	probeEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"status":"ok"}`)
	}))
	defer server.Close()
	t.Setenv("ILNMORS_MCP_PORT", serverPort(t, server))
	t.Setenv("ILNMORS_MCP_HOST", "ignored.example")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	var stderr bytes.Buffer
	if code := run(&stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
	t.Setenv("ILNMORS_MCP_UI_PORT", serverPort(t, server))
	if code := run(&stderr); code != 0 {
		t.Fatalf("UI check failed: %d", code)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "secret", 503) }))
	defer bad.Close()
	t.Setenv("ILNMORS_MCP_UI_PORT", serverPort(t, bad))
	if code := run(&stderr); code != 1 || stderr.String() != "MCP healthcheck failed\n" {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
}

func TestRunConfigAndSafeFailure(t *testing.T) {
	probeEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"status":"ok"}`) }))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("server:\n  port: "+serverPort(t, server)+"\n  auth_token: secret-value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ILNMORS_MCP_CONFIG", path)
	t.Setenv("ILNMORS_MCP_PORT", "not-a-port")
	var stderr bytes.Buffer
	if code := run(&stderr); code != 0 {
		t.Fatalf("config port did not override env: %d %q", code, stderr.String())
	}
	if err := os.WriteFile(path, []byte("server: [secret-value"), 0600); err != nil {
		t.Fatal(err)
	}
	if code := run(&stderr); code != 1 || stderr.String() != "MCP healthcheck failed\n" {
		t.Fatalf("unsafe failure code=%d stderr=%q", code, stderr.String())
	}
}

func TestRunDoesNotFollowRedirect(t *testing.T) {
	probeEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/secret", 302) }))
	defer server.Close()
	t.Setenv("ILNMORS_MCP_PORT", serverPort(t, server))
	var stderr bytes.Buffer
	if run(&stderr) != 1 {
		t.Fatal("accepted redirect")
	}
}

func TestHealthyTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	port, err := strconv.Atoi(serverPort(t, server))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if healthy(&http.Client{Timeout: requestTimeout}, port) {
		t.Fatal("accepted stalled endpoint")
	}
	if elapsed := time.Since(start); elapsed < requestTimeout || elapsed > requestTimeout+2*time.Second {
		t.Fatalf("unexpected timeout %s", elapsed)
	}
}
