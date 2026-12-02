package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func invoke(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, err bytes.Buffer
	code := run(args, &out, &err)
	return code, out.String(), err.String()
}
func setup(t *testing.T) {
	t.Helper()
	t.Setenv("ILNMORS_MCP_ACCESS_KEY", "test-access-key")
	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("ILNMORS_MCP_USER_EMAIL", "admin@example")
	t.Setenv("ILNMORS_MCP_USER_ROLE", "admin")
}
func write(t *testing.T, path string, b []byte) {
	t.Helper()
	if e := os.WriteFile(path, b, 0600); e != nil {
		t.Fatal(e)
	}
}
func TestLegacyUpload(t *testing.T) {
	setup(t)
	payload := bytes.Repeat([]byte("streaming file\n"), 12000)
	sum := sha256.Sum256(payload)
	local := filepath.Join(t.TempDir(), "file.txt")
	write(t, local, payload)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.URL.Path != "/mcp/pim/files/docs/a b.txt" || r.Header.Get("Authorization") != "Bearer test-access-key" || r.Header.Get("X-Client-User-Email") != "admin@example" || r.Header.Get("If-Match") != `"current"` || r.ContentLength != int64(len(payload)) {
			t.Errorf("unexpected request: %s %s %v", r.Method, r.URL.Path, r.Header)
		}
		got, e := io.ReadAll(r.Body)
		if e != nil || !bytes.Equal(got, payload) {
			t.Error("body mismatch")
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "bytes": len(payload), "sha256": hex.EncodeToString(sum[:]), "etag": `"next"`})
	}))
	defer s.Close()
	code, out, err := invoke(t, "--url", s.URL+"/mcp/pim/", "upload", local, "/docs/a b.txt", "--etag", `"current"`)
	if code != 0 || err != "" || !strings.Contains(out, `"path":"/docs/a b.txt"`) {
		t.Fatalf("%d %s %s", code, out, err)
	}
}
func TestGenericProbeAndParams(t *testing.T) {
	setup(t)
	local := filepath.Join(t.TempDir(), "source.bin")
	write(t, local, []byte("data"))
	var paths []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		io.Copy(io.Discard, r.Body)
		if r.URL.RawQuery != "tag=a+b&tag=c%2Fd" || r.Header.Get("X-File-Name") != "a%20b.bin" || r.Header.Get("If-None-Match") != "*" {
			t.Error("invalid generic headers/query")
		}
		if strings.Contains(r.URL.Path, "/pim/") {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, `{"ok":true,"id":"remote-id","domain":"evil","bytes":99}`)
	}))
	defer s.Close()
	code, out, err := invoke(t, "--url", s.URL, "upload", "--service", "svc", "--kind", "attachment", local, "--param", "tag=a b", "--param=tag=c/d", "--filename", "a b.bin")
	if code != 0 || len(paths) != 2 || !strings.Contains(out, `"domain":"knowledge"`) || !strings.Contains(out, `"bytes":4`) || !strings.Contains(out, "remote-id") {
		t.Fatalf("%d %s %s %v", code, out, err, paths)
	}
}
func TestDownloadAtomicAndRange(t *testing.T) {
	setup(t)
	dest := filepath.Join(t.TempDir(), "result.bin")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("encoding")
		}
		w.Header().Set("ETag", `"v1"`)
		if r.Header.Get("Range") != "" {
			if r.Header.Get("Range") != "bytes=1-3" {
				t.Error("range")
			}
			w.Header().Set("Content-Range", "bytes 1-3/5")
			w.Header().Set("Content-Length", "3")
			w.WriteHeader(206)
			fmt.Fprint(w, "bcd")
			return
		}
		fmt.Fprint(w, "abcde")
	}))
	defer s.Close()
	args := []string{"--url", s.URL, "download", "a.bin", dest}
	if code, _, err := invoke(t, args...); code != 0 {
		t.Fatal(err)
	}
	info, e := os.Stat(dest)
	if e != nil || info.Mode().Perm() != 0600 {
		t.Fatal("destination mode", e)
	}
	if code, _, _ := invoke(t, args...); code != 1 {
		t.Fatal("overwrite allowed")
	}
	args = append(args, "--overwrite", "--range", "bytes=1-3")
	if code, _, err := invoke(t, args...); code != 0 {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(dest)
	if string(b) != "bcd" {
		t.Fatalf("%q", b)
	}
	entries, _ := os.ReadDir(filepath.Dir(dest))
	if len(entries) != 1 {
		t.Fatal("temporary files leaked")
	}
}
func TestDownloadFailuresPreserveFile(t *testing.T) {
	for _, mode := range []string{"truncated", "encoded", "redirect", "range"} {
		t.Run(mode, func(t *testing.T) {
			setup(t)
			dir := t.TempDir()
			dest := filepath.Join(dir, "dest")
			write(t, dest, []byte("original"))
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "truncated":
					w.Header().Set("Content-Length", "20")
					fmt.Fprint(w, "short")
				case "encoded":
					w.Header().Set("Content-Encoding", "gzip")
					fmt.Fprint(w, "encoded")
				case "redirect":
					w.Header().Set("Location", "http://example.com/private")
					w.WriteHeader(302)
				case "range":
					w.Header().Set("Content-Range", "bytes 9-10/11")
					w.WriteHeader(206)
					fmt.Fprint(w, "xx")
				}
			}))
			defer s.Close()
			args := []string{"--url", s.URL, "download", "remote", dest, "--overwrite"}
			if mode == "range" {
				args = append(args, "--range", "bytes=1-2")
			}
			code, out, err := invoke(t, args...)
			if code != 1 || out != "" || strings.Contains(err, s.URL) || strings.Contains(err, "test-access-key") {
				t.Fatalf("%d %s %s", code, out, err)
			}
			b, _ := os.ReadFile(dest)
			if string(b) != "original" {
				t.Fatal("destination changed")
			}
			entries, _ := os.ReadDir(dir)
			if len(entries) != 1 {
				t.Fatal("temp leak")
			}
		})
	}
}
func TestUploadResponseValidation(t *testing.T) {
	for _, body := range []string{`{"ok":true,"bytes":99,"sha256":"bad"}`, `[]`, `{"ok":false}`, strings.Repeat("x", 4097)} {
		t.Run(fmt.Sprint(len(body)), func(t *testing.T) {
			setup(t)
			local := filepath.Join(t.TempDir(), "source")
			write(t, local, []byte("data"))
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); fmt.Fprint(w, body) }))
			defer s.Close()
			if code, _, _ := invoke(t, "--url", s.URL, "upload", local, "remote"); code != 1 {
				t.Fatal("accepted invalid response")
			}
		})
	}
}
func TestCustomCA(t *testing.T) {
	setup(t)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "secure") }))
	defer s.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	write(t, ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))
	dest := filepath.Join(dir, "download")
	if code, _, err := invoke(t, "--url", s.URL, "--ca-bundle", ca, "download", "remote", dest); code != 0 {
		t.Fatal(err)
	}
	// SSL_CERT_FILE is the Python/httpx custom CA mechanism and remains supported.
	t.Setenv("SSL_CERT_FILE", ca)
	if code, _, err := invoke(t, "--url", s.URL, "download", "remote", dest, "--overwrite"); code != 0 {
		t.Fatal(err)
	}
}
func TestKeyFile(t *testing.T) {
	setup(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "key")
	write(t, p, []byte("file-key\n"))
	if k, e := readKey(p); e != nil || k != "file-key\n" {
		t.Fatal(k, e)
	}
	link := filepath.Join(dir, "link")
	if e := os.Symlink(p, link); e != nil {
		t.Fatal(e)
	}
	if _, e := readKey(link); e == nil {
		t.Fatal("symlink accepted")
	}
	os.Chmod(p, 0644)
	if _, e := readKey(p); e == nil {
		t.Fatal("public key file accepted")
	}
	os.Chmod(p, 0600)
	write(t, p, bytes.Repeat([]byte("x"), 4097))
	if _, e := readKey(p); e == nil {
		t.Fatal("large key accepted")
	}
	write(t, p, []byte{255})
	if _, e := readKey(p); e == nil {
		t.Fatal("invalid UTF8 accepted")
	}
}
func TestValidation(t *testing.T) {
	for _, p := range []string{"", "..", "a/../b", "a//b", "//host/a", "https://host/a", "a?b", "a#b", `a\b`, "a/%2fb", "a/%252e%252e/b", "a/%0a", "a/"} {
		if _, e := remotePath(p); e == nil {
			t.Errorf("accepted %q", p)
		}
	}
	for _, u := range []string{"http://example.com", "https://user:pass@example.com", "https://example.com?q=x", "https://example.com/#frag", "ftp://localhost"} {
		if _, e := origin(u); e == nil {
			t.Errorf("accepted %s", u)
		}
	}
	for _, u := range []string{"http://localhost", "http://[::1]", "http://mcp.internal", "https://example.com"} {
		if _, e := origin(u); e != nil {
			t.Error(e)
		}
	}
	setup(t)
	for _, args := range [][]string{{}, {"--url", "http://localhost", "upload", "a"}, {"--url", "http://localhost", "download", "a", "b", "--service", "s"}, {"--url", "http://localhost", "upload", "a", "b", "--etag", "weak"}, {"--url", "http://localhost", "download", "a", "b", "--range", "bytes=oops"}, {"--url", "http://localhost", "upload", "a", "b", "--unknown", "secret"}} {
		code, out, err := invoke(t, args...)
		if code == 0 || out != "" || strings.Contains(err, "secret") {
			t.Errorf("%v: %d %s %s", args, code, out, err)
		}
	}
	t.Setenv("ILNMORS_MCP_ACCESS_KEY", "bad\nkey")
	if _, e := headers(options{}); e == nil {
		t.Fatal("newline key accepted")
	}
	t.Setenv("ILNMORS_MCP_ACCESS_KEY", "key")
	t.Setenv("ILNMORS_MCP_USER_EMAIL", "bad\nemail")
	if _, e := headers(options{}); e == nil {
		t.Fatal("newline identity accepted")
	}
}
func TestContentRange(t *testing.T) {
	for _, v := range []struct {
		request, response string
		length            int64
		ok                bool
	}{
		{"bytes=0-2", "bytes 0-2/3", 3, true}, {"bytes=1-", "bytes 1-2/3", 2, true}, {"bytes=-2", "bytes 1-2/3", 2, true}, {"bytes=-8", "bytes 0-2/3", 3, true},
		{"bytes=0-2", "bytes 0-2/3", 2, false}, {"bytes=0-2", "bytes 1-2/3", 2, false}, {"bytes=1-", "bytes 1-1/3", 1, false}, {"bytes=-0", "bytes 0-2/3", 3, false},
	} {
		if e := validateContentRange(v.request, v.response, v.length); (e == nil) != v.ok {
			t.Errorf("%+v: %v", v, e)
		}
	}
}

func TestGenericDownloadProbing(t *testing.T) {
	for _, status := range []int{200, 403, 404} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			setup(t)
			dir := t.TempDir()
			dest := filepath.Join(dir, "result")
			key := filepath.Join(dir, "key")
			write(t, key, []byte("key-from-file\n"))
			calls := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Header.Get("Authorization") != "Bearer key-from-file" {
					t.Error("key file did not override environment")
				}
				if status == 200 && calls == 1 {
					w.WriteHeader(404)
					return
				}
				w.WriteHeader(status)
				fmt.Fprint(w, "downloaded")
			}))
			defer s.Close()
			code, out, err := invoke(t, "--url", s.URL, "--key-file", key, "download", dest, "--service", "s", "--kind", "k")
			switch status {
			case 200:
				if code != 0 || calls != 2 || !strings.Contains(out, `"domain":"knowledge"`) {
					t.Fatalf("%d %s %s calls=%d", code, out, err, calls)
				}
			case 403:
				if code != 1 || calls != 1 {
					t.Fatalf("code=%d calls=%d", code, calls)
				}
			case 404:
				if code != 1 || calls != 4 {
					t.Fatalf("code=%d calls=%d", code, calls)
				}
			}
			entries, _ := filepath.Glob(filepath.Join(dir, ".mcp-download-*"))
			if len(entries) != 0 {
				t.Fatal("temp leak")
			}
		})
	}
}

func TestCLISemanticExitCodes(t *testing.T) {
	setup(t)
	for _, tt := range []struct {
		args []string
		code int
	}{
		{[]string{"--url", "http://localhost", "upload", "a"}, 1},
		{[]string{"--url", "http://localhost", "upload", "a", "b", "--etag", "W/\"weak\""}, 1},
		{[]string{"--url", "http://localhost", "download", "a", "--service", "s"}, 1},
		{[]string{"--url", "http://localhost", "download", "a", "b", "--unknown"}, 2},
	} {
		if code, _, err := invoke(t, tt.args...); code != tt.code {
			t.Errorf("%v: %d %s", tt.args, code, err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUploadRejectsChangedSource(t *testing.T) {
	local := filepath.Join(t.TempDir(), "source")
	write(t, local, []byte("before"))
	c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		// Change the same open inode after the initial hash and before sending bytes.
		if e := os.WriteFile(local, []byte("after!"), 0600); e != nil {
			t.Fatal(e)
		}
		if _, e := io.Copy(io.Discard, r.Body); e != nil {
			t.Fatal(e)
		}
		return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Header: make(http.Header)}, nil
	})}
	if _, _, e := upload(c, "http://localhost/upload", local, make(http.Header), "", true); e == nil || !strings.Contains(e.Error(), "changed during upload") {
		t.Fatalf("unexpected error %v", e)
	}
}
