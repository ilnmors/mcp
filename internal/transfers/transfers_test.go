package transfers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ilnmors/ilnmors-mcp/internal/accesskeys"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/mcpproto"
)

const endpoint = "/mcp/knowledge/transfer/outline/attachment"

func mustRegister(t *testing.T, r *TransferRegistry, k TransferKind) {
	t.Helper()
	if err := r.Register(k); err != nil {
		t.Fatal(err)
	}
}
func uploadKind(fn UploadHandler) TransferKind {
	return TransferKind{Domain: "knowledge", Service: "outline", Kind: "attachment", MaxBytes: 8, Upload: fn}
}
func downloadKind(fn DownloadHandler) TransferKind {
	return TransferKind{Domain: "knowledge", Service: "outline", Kind: "attachment", Download: fn}
}
func request(r *TransferRegistry, method, path string, body io.Reader, headers map[string]string, user *mcpproto.RequestUser) *httptest.ResponseRecorder {
	q := httptest.NewRequest(method, path, body)
	for k, v := range headers {
		q.Header.Set(k, v)
	}
	if user != nil {
		q = q.WithContext(mcpproto.WithUser(q.Context(), *user))
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, q)
	return w
}
func TestRegistryValidationAndIsolation(t *testing.T) {
	r := NewRegistry(nil)
	valid := uploadKind(func(context.Context, UploadRequest) (map[string]any, error) { return map[string]any{}, nil })
	for _, change := range []func(*TransferKind){func(k *TransferKind) { k.Service = "../x" }, func(k *TransferKind) { k.Kind = "" }, func(k *TransferKind) { k.Domain = "bad" }, func(k *TransferKind) { k.MaxBytes = -1 }, func(k *TransferKind) { k.Upload = nil }, func(k *TransferKind) { k.ContentTypes = []string{} }, func(k *TransferKind) { k.ContentTypes = []string{"*/*"} }} {
		bad := valid
		change(&bad)
		if r.Register(bad) == nil {
			t.Fatalf("accepted %#v", bad)
		}
	}
	valid.ContentTypes = []string{"Text/*"}
	mustRegister(t, r, valid)
	valid.ContentTypes[0] = "bad"
	got, _ := r.Get("outline", "attachment")
	if got.ContentTypes[0] != "text/*" {
		t.Fatal(got)
	}
	got.ContentTypes[0] = "bad"
	got, _ = r.Get("outline", "attachment")
	if got.ContentTypes[0] != "text/*" {
		t.Fatal("Get aliases registry")
	}
	info, err := r.TransferInfo("outline", "attachment", map[string]string{"z": "last", "a": "first"})
	if err != nil || info["endpoint"] != endpoint {
		t.Fatal(info, err)
	}
	if fmt.Sprint(info["required_params"]) != "[a z]" {
		t.Fatal(info)
	}
	r.Unregister("outline", "attachment")
	if _, ok := r.Get("outline", "attachment"); ok {
		t.Fatal("not unregistered")
	}
	valid.ContentTypes = []string{"text/*"}
	mustRegister(t, r, valid)
	r.Clear()
	if _, err = r.TransferInfo("outline", "attachment", nil); err == nil {
		t.Fatal("missing error")
	}
}
func TestUploadSpoolMetadataAndCleanup(t *testing.T) {
	r := NewRegistry(nil)
	before, _ := os.ReadDir("/tmp")
	names := map[string]bool{}
	for _, e := range before {
		names[e.Name()] = true
	}
	called := false
	mustRegister(t, r, uploadKind(func(ctx context.Context, u UploadRequest) (map[string]any, error) {
		called = true
		b, err := io.ReadAll(u.Body)
		if err != nil || !bytes.Equal(b, []byte{0, 1, 2, 255}) {
			t.Fatal(b, err)
		}
		if u.Size != 4 || u.ContentType != "text/plain" || u.Filename != "hello.txt" || u.Params["x"] != "last" || u.SHA256 != "3d1f57c984978ef98a18378c8166c1cb8ede02c03eeb6aee7e2f121dfeee3e56" {
			t.Fatal(u)
		}
		entries, _ := os.ReadDir("/tmp")
		found := false
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "ilnmors-transfer-") && !names[e.Name()] {
				found = true
				st, err := os.Stat("/tmp/" + e.Name())
				if err != nil || st.Mode().Perm() != 0600 {
					t.Fatal(st, err)
				}
			}
		}
		if !found {
			t.Fatal("no private spool")
		}
		return map[string]any{"bytes": u.Size}, nil
	}))
	w := request(r, "PUT", endpoint+"?x=first&x=last", bytes.NewReader([]byte{0, 1, 2, 255}), map[string]string{"Content-Type": "Text/Plain; charset=utf-8", "X-File-Name": "..%2Fhello.txt"}, nil)
	if w.Code != 200 || !called || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal(w.Code, w.Body.String())
	}
	after, _ := os.ReadDir("/tmp")
	for _, e := range after {
		if strings.HasPrefix(e.Name(), "ilnmors-transfer-") && !names[e.Name()] {
			t.Fatalf("spool leaked: %s", e.Name())
		}
	}
}

type explodingReader struct{}

func (explodingReader) Read([]byte) (int, error) { panic("body read before rejection") }
func TestUploadValidationBeforeMutation(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		headers    map[string]string
		length     int64
		status     int
	}{
		{"declared oversized", "", map[string]string{"Content-Length": "9"}, -1, 413},
		{"negative length", "", map[string]string{"Content-Length": "-1"}, -1, 413},
		{"invalid length", "", map[string]string{"Content-Length": "x"}, -1, 413},
		{"stream oversized", "123456789", nil, -1, 413},
		{"mismatch", "12", map[string]string{"Content-Length": "3"}, -1, 400},
		{"bad mime", "x", map[string]string{"Content-Type": "bad"}, -1, 400},
		{"disallowed mime", "x", map[string]string{"Content-Type": "image/png"}, -1, 415},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry(nil)
			k := uploadKind(func(context.Context, UploadRequest) (map[string]any, error) {
				t.Fatal("backend called")
				return nil, nil
			})
			k.ContentTypes = []string{"text/*"}
			mustRegister(t, r, k)
			q := httptest.NewRequest("PUT", endpoint, strings.NewReader(tc.body))
			q.ContentLength = tc.length
			q.Header.Set("Content-Type", "text/plain")
			for n, v := range tc.headers {
				q.Header.Set(n, v)
			}
			if tc.name == "declared oversized" {
				q.Body = io.NopCloser(explodingReader{})
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, q)
			if w.Code != tc.status {
				t.Fatal(w.Code, w.Body.String())
			}
		})
	}
}
func TestUploadPreconditionsAndBackendErrors(t *testing.T) {
	r := NewRegistry(nil)
	calls := 0
	k := uploadKind(func(_ context.Context, u UploadRequest) (map[string]any, error) {
		calls++
		if u.IfMatch == `"stale"` {
			return nil, &HTTPError{412, "precondition_failed"}
		}
		if u.IfNoneMatch != "*" && u.IfMatch != `"current"` {
			t.Fatal(u)
		}
		return map[string]any{}, nil
	})
	k.RequirePrecondition = true
	mustRegister(t, r, k)
	for _, tc := range []struct {
		headers map[string]string
		status  int
	}{{nil, 428}, {map[string]string{"If-Match": `W/"weak"`}, 428}, {map[string]string{"If-Match": `"current"`, "If-None-Match": "*"}, 428}, {map[string]string{"If-None-Match": "*"}, 200}, {map[string]string{"If-Match": `"current"`}, 200}, {map[string]string{"If-Match": `"stale"`}, 412}} {
		w := request(r, "PUT", endpoint, strings.NewReader("raw"), tc.headers, nil)
		if w.Code != tc.status {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if calls != 3 {
		t.Fatal(calls)
	}
	for _, tc := range []struct {
		err    error
		status int
	}{{mcpproto.ErrPermissionDenied, 403}, {ErrInvalidParams, 400}, {errors.New("password=private upstream body"), 502}} {
		k.RequirePrecondition = false
		k.Upload = func(context.Context, UploadRequest) (map[string]any, error) { return nil, tc.err }
		mustRegister(t, r, k)
		w := request(r, "PUT", endpoint, nil, nil, nil)
		if w.Code != tc.status || strings.Contains(w.Body.String(), "private") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	k.Upload = func(context.Context, UploadRequest) (map[string]any, error) {
		return map[string]any{"bad": make(chan int)}, nil
	}
	mustRegister(t, r, k)
	if w := request(r, "PUT", endpoint, nil, nil, nil); w.Code != 502 {
		t.Fatal(w.Code)
	}
}

type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error { b.closed = true; return nil }
func TestDownloadRangesAndConditional(t *testing.T) {
	for _, tc := range []struct {
		rangeHeader, match string
		status             int
		body, contentRange string
	}{{"", "", 200, "0123456789", ""}, {"bytes=2-4", "", 206, "234", "bytes 2-4/10"}, {"bytes=8-", "", 206, "89", "bytes 8-9/10"}, {"bytes=-3", "", 206, "789", "bytes 7-9/10"}, {"bytes=0-99", "", 206, "0123456789", "bytes 0-9/10"}, {"bytes=10-", "", 416, "", "bytes */10"}, {"bytes=4-2", "", 400, "", ""}, {"bytes=0-1,4-5", "", 400, "", ""}, {"", "\"stale\"", 412, "", ""}, {"", `W/"v1"`, 412, "", ""}, {"", `"stale", "v1"`, 200, "0123456789", ""}, {"", "*", 200, "0123456789", ""}} {
		t.Run(tc.rangeHeader+tc.match, func(t *testing.T) {
			r := NewRegistry(nil)
			b := &trackedBody{Reader: strings.NewReader("0123456789")}
			n := int64(10)
			called := false
			mustRegister(t, r, downloadKind(func(_ context.Context, d DownloadRequest) (*DownloadResponse, error) {
				called = true
				if d.Range != tc.rangeHeader || d.IfMatch != tc.match {
					t.Fatal(d)
				}
				return &DownloadResponse{Body: b, ContentLength: &n, ContentType: "text/plain", Filename: "../name.txt", Headers: http.Header{"Etag": []string{`"v1"`}, "Set-Cookie": []string{"secret"}}}, nil
			}))
			w := request(r, "GET", endpoint, nil, map[string]string{"Range": tc.rangeHeader, "If-Match": tc.match}, nil)
			if w.Code != tc.status {
				t.Fatal(w.Code, w.Body.String())
			}
			if tc.status < 300 && w.Body.String() != tc.body {
				t.Fatal(w.Body.String())
			}
			if w.Header().Get("Content-Range") != tc.contentRange {
				t.Fatal(w.Header())
			}
			if called && !b.closed {
				t.Fatal("body not closed")
			}
			if w.Header().Get("Set-Cookie") != "" {
				t.Fatal("unsafe header")
			}
			if tc.status < 300 && (w.Header().Get("ETag") != `"v1"` || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Disposition") != "attachment; filename*=UTF-8''name.txt") {
				t.Fatal(w.Header())
			}
		})
	}
}
func TestDownloadPassThroughAndCleanup(t *testing.T) {
	r := NewRegistry(nil)
	b := &trackedBody{Reader: strings.NewReader("abc")}
	n := int64(3)
	k := downloadKind(func(context.Context, DownloadRequest) (*DownloadResponse, error) {
		return &DownloadResponse{Body: b, Status: 206, ContentLength: &n, ContentType: "invalid", Headers: http.Header{"Content-Range": []string{"bytes 1-3/5"}, "Etag": []string{"bad\r\nheader"}}}, nil
	})
	mustRegister(t, r, k)
	w := request(r, "GET", endpoint, nil, map[string]string{"Range": "bytes=1-3"}, nil)
	if w.Code != 206 || w.Body.String() != "abc" || !b.closed || w.Header().Get("Content-Type") != "application/octet-stream" || w.Header().Get("Etag") != "" {
		t.Fatal(w.Code, w.Header(), w.Body.String())
	}
	for _, status := range []int{302, 404, 0} {
		b = &trackedBody{Reader: strings.NewReader("abc")}
		k.Download = func(context.Context, DownloadRequest) (*DownloadResponse, error) {
			return &DownloadResponse{Body: b, Status: status}, nil
		}
		mustRegister(t, r, k)
		w = request(r, "GET", endpoint, nil, nil, nil)
		expected := status
		if status == 302 {
			expected = 502
		}
		if status == 0 {
			expected = 200
		}
		if w.Code != expected || !b.closed {
			t.Fatal(w.Code, b.closed)
		}
	}
}
func TestAuthorizationAndRoutes(t *testing.T) {
	r := NewRegistry(nil)
	k := uploadKind(func(context.Context, UploadRequest) (map[string]any, error) { return map[string]any{}, nil })
	k.Download = func(context.Context, DownloadRequest) (*DownloadResponse, error) {
		return &DownloadResponse{Body: io.NopCloser(strings.NewReader("raw"))}, nil
	}
	mustRegister(t, r, k)
	for _, tc := range []struct {
		method, path string
		user         mcpproto.RequestUser
		headers      map[string]string
		status       int
	}{{"GET", endpoint, mcpproto.RequestUser{Scopes: mcpproto.NewStringSet("read")}, nil, 200}, {"PUT", endpoint, mcpproto.RequestUser{Scopes: mcpproto.NewStringSet("read")}, nil, 403}, {"GET", endpoint, mcpproto.RequestUser{Scopes: mcpproto.NewStringSet()}, nil, 403}, {"GET", endpoint, mcpproto.RequestUser{Domains: mcpproto.NewStringSet("home")}, nil, 403}, {"GET", endpoint, mcpproto.RequestUser{Email: "owner@example.com", AuthVia: mcpproto.AuthViaAPIKeyPersonal}, map[string]string{"X-Client-User-Email": "other@example.com"}, 403}, {"GET", endpoint, mcpproto.RequestUser{Email: "owner@example.com", AuthVia: mcpproto.AuthViaAPIKeyPersonal}, map[string]string{"X-Client-User-Email": " OWNER@example.com "}, 200}, {"POST", endpoint, mcpproto.RequestUser{}, nil, 405}, {"GET", "/mcp/home/transfer/outline/attachment", mcpproto.RequestUser{}, nil, 404}, {"GET", "/unrelated", mcpproto.RequestUser{}, nil, 404}} {
		w := request(r, tc.method, tc.path, nil, tc.headers, &tc.user)
		if w.Code != tc.status {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}
func TestCancellationAndConcurrency(t *testing.T) {
	r := NewRegistry(nil)
	k := uploadKind(func(context.Context, UploadRequest) (map[string]any, error) { return map[string]any{}, nil })
	mustRegister(t, r, k)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	q := httptest.NewRequest("PUT", endpoint, strings.NewReader("abc")).WithContext(ctx)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, q)
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_ = r.Register(k)
				r.Get("outline", "attachment")
				r.TransferInfo("outline", "attachment", nil)
			}
		}()
	}
	wg.Wait()
	w = request(r, "PUT", endpoint, strings.NewReader("abc"), nil, nil)
	var payload map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || payload["ok"] != true {
		t.Fatal(payload, err)
	}
}

func TestUploadExactCapUnknownLengthAndFilename(t *testing.T) {
	r := NewRegistry(nil)
	mustRegister(t, r, uploadKind(func(_ context.Context, u UploadRequest) (map[string]any, error) {
		b, err := io.ReadAll(u.Body)
		if err != nil || string(b) != "12345678" || u.Size != 8 || u.Filename != "queried.bin" {
			t.Fatal(u, err)
		}
		return map[string]any{"ok": false}, nil
	}))
	q := httptest.NewRequest("PUT", endpoint+"?filename=..%2Fqueried.bin", strings.NewReader("12345678"))
	q.ContentLength = -1
	w := httptest.NewRecorder()
	r.ServeHTTP(w, q)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":false`) {
		t.Fatal(w.Code, w.Body.String())
	}
}
func TestDownloadFailuresAndOps(t *testing.T) {
	r := NewRegistry(nil)
	for _, tc := range []struct {
		response *DownloadResponse
		err      error
		status   int
	}{
		{nil, nil, 502}, {&DownloadResponse{}, nil, 502}, {nil, mcpproto.ErrPermissionDenied, 403}, {nil, ErrInvalidParams, 400}, {nil, errors.New("token=private response body"), 502},
	} {
		mustRegister(t, r, downloadKind(func(context.Context, DownloadRequest) (*DownloadResponse, error) { return tc.response, tc.err }))
		w := request(r, "GET", endpoint, nil, nil, nil)
		if w.Code != tc.status || strings.Contains(w.Body.String(), "private") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	b := &trackedBody{Reader: strings.NewReader("raw")}
	mustRegister(t, r, downloadKind(func(context.Context, DownloadRequest) (*DownloadResponse, error) {
		return &DownloadResponse{Body: b}, nil
	}))
	w := request(r, "GET", endpoint, nil, map[string]string{"Range": "bytes=1-"}, nil)
	if w.Code != 502 || !b.closed {
		t.Fatal(w.Code, b.closed)
	}
	k := downloadKind(func(context.Context, DownloadRequest) (*DownloadResponse, error) {
		return &DownloadResponse{Body: io.NopCloser(strings.NewReader("raw"))}, nil
	})
	k.Domain = "ops"
	mustRegister(t, r, k)
	if w = request(r, "GET", "/mcp/ops/transfer/outline/attachment", nil, nil, nil); w.Code != 403 {
		t.Fatal(w.Code)
	}
	admin := mcpproto.RequestUser{Role: "admin"}
	if w = request(r, "GET", "/mcp/ops/transfer/outline/attachment", nil, nil, &admin); w.Code != 200 {
		t.Fatal(w.Code)
	}
}
func TestDownloadBrokenStreamClosesBody(t *testing.T) {
	r := NewRegistry(nil)
	b := &trackedBody{Reader: strings.NewReader("short")}
	n := int64(20)
	mustRegister(t, r, downloadKind(func(context.Context, DownloadRequest) (*DownloadResponse, error) {
		return &DownloadResponse{Body: b, ContentLength: &n}, nil
	}))
	defer func() {
		if recovered := recover(); recovered != http.ErrAbortHandler {
			t.Errorf("expected connection abort, got %v", recovered)
		}
		if !b.closed {
			t.Error("stream not closed")
		}
	}()
	request(r, "GET", endpoint, nil, nil, nil)
}
func TestFilenameAndRangeSyntax(t *testing.T) {
	for raw, want := range map[string]string{"../.hidden": "hidden", "C:\\dir\\file.txt": "file.txt", "%0D%0Aname": "name", "%zz": "", "...": ""} {
		if got := safeFilename(raw); got != want {
			t.Fatalf("%q: %q", raw, got)
		}
	}
	for _, raw := range []string{"items=0-1", "bytes=", "bytes=-0", "bytes=a-b", "bytes=1-2-3", "bytes=+1-3", "bytes=1-999999999999999999999999"} {
		if _, _, err := parseRange(raw, 10); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestETagListsWithOpaqueCommas(t *testing.T) {
	for _, tc := range []struct {
		condition, current string
		want               bool
	}{
		{`"a,b"`, `"a,b"`, true},
		{`"stale", "a,b"`, `"a,b"`, true},
		{`W/"a,b", "different"`, `"a,b"`, false},
		{`"a,b", invalid`, `"a,b"`, false},
		{`"a,b",`, `"a,b"`, false},
		{`"a,b" "other"`, `"a,b"`, false},
	} {
		if got := matchesETag(tc.condition, tc.current); got != tc.want {
			t.Errorf("%s: %v", tc.condition, got)
		}
	}
}

type streamRecorder struct {
	*httptest.ResponseRecorder
	first chan struct{}
	once  sync.Once
}

func (w *streamRecorder) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	w.once.Do(func() { close(w.first) })
	return n, err
}

func TestDownloadWritesBeforeSourceCompletes(t *testing.T) {
	r := NewRegistry(nil)
	reader, writer := io.Pipe()
	first := make(chan struct{})
	producerErr := make(chan error, 1)
	raw := []byte{0, 255, 7, 128}
	mustRegister(t, r, downloadKind(func(context.Context, DownloadRequest) (*DownloadResponse, error) {
		return &DownloadResponse{Body: reader}, nil
	}))
	go func() {
		defer writer.Close()
		if _, err := writer.Write(raw); err != nil {
			producerErr <- err
			return
		}
		select {
		case <-first:
		case <-time.After(time.Second):
			err := errors.New("handler buffered source instead of streaming")
			_ = writer.CloseWithError(err)
			producerErr <- err
			return
		}
		_, err := writer.Write(raw)
		producerErr <- err
	}()
	w := &streamRecorder{ResponseRecorder: httptest.NewRecorder(), first: first}
	r.ServeHTTP(w, httptest.NewRequest("GET", endpoint, nil))
	if err := <-producerErr; err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), append(append([]byte{}, raw...), raw...)) {
		t.Fatal(w.Code, w.Body.Bytes())
	}
}

func TestTransportPropagatesAuthenticatedTransferIdentity(t *testing.T) {
	registry := NewRegistry(nil)
	var got mcpproto.RequestUser
	mustRegister(t, registry, downloadKind(func(_ context.Context, req DownloadRequest) (*DownloadResponse, error) {
		got = req.User
		return &DownloadResponse{Body: io.NopCloser(strings.NewReader("raw"))}, nil
	}))
	keys := accesskeys.NewMemoryAccessKeyStore()
	key, err := accesskeys.ImportExistingKey("transfer-personal-key", accesskeys.ImportOptions{Kind: "personal", Owner: "owner@example.com", Role: "user", Domains: []string{"knowledge"}, Scopes: []string{"read"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.Create(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	server := mcpproto.NewServer(mcpproto.Options{AccessKeyStore: keys, Transfers: registry})
	q := httptest.NewRequest("GET", endpoint, nil)
	q.Header.Set("Authorization", "Bearer transfer-personal-key")
	w := httptest.NewRecorder()
	server.ServeHTTP(w, q)
	if w.Code != 200 || got.Email != "owner@example.com" || got.AuthVia != mcpproto.AuthViaAPIKeyPersonal || got.HasScope("write") {
		t.Fatal(w.Code, got)
	}
	q.Header.Set("X-Client-User-Email", "other@example.com")
	w = httptest.NewRecorder()
	server.ServeHTTP(w, q)
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
}
