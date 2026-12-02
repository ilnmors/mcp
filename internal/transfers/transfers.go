// Package transfers serves authenticated raw bytes outside MCP model messages.
// Authentication middleware must populate internal/mcpproto before dispatch.
package transfers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/mcpproto"
)

const DefaultMaxBytes int64 = 512 * 1024 * 1024

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var mediaPattern = regexp.MustCompile(`^[a-zA-Z0-9!#$&^_.+-]+/[a-zA-Z0-9!#$&^_.+-]+$`)
var typePattern = regexp.MustCompile(`^[a-zA-Z0-9!#$&^_.+-]+/(?:\*|[a-zA-Z0-9!#$&^_.+-]+)$`)
var etagPattern = regexp.MustCompile(`^"[\x21\x23-\x7e]*"$`)

// UploadRequest exposes a fully validated, private spool valid during Upload.
// Handlers must apply IfMatch/IfNoneMatch atomically at the backend, returning
// HTTPError{Status:412} if a supplied precondition does not hold.
type UploadRequest struct {
	Config                *config.AppConfig
	User                  mcpproto.RequestUser
	Params                map[string]string
	Filename, ContentType string
	Size                  int64
	SHA256                string
	Body                  io.Reader
	IfMatch, IfNoneMatch  string
}
type DownloadRequest struct {
	Config         *config.AppConfig
	User           mcpproto.RequestUser
	Params         map[string]string
	Range, IfMatch string
}
type UploadHandler func(context.Context, UploadRequest) (map[string]any, error)
type DownloadHandler func(context.Context, DownloadRequest) (*DownloadResponse, error)

// DownloadResponse owns Body; the registry closes it on every response path.
// ContentLength nil means unknown. A backend may honor Range itself with 206,
// or return 200 with a known length and let the registry select a single range.
type DownloadResponse struct {
	Body                  io.ReadCloser
	Status                int
	ContentType, Filename string
	ContentLength         *int64
	Headers               http.Header
}
type TransferKind struct {
	Service, Kind, Domain string
	MaxBytes              int64
	ContentTypes          []string
	RequirePrecondition   bool
	Upload                UploadHandler
	Download              DownloadHandler
}

// HTTPError reports a safe machine-readable error without backend details.
type HTTPError struct {
	Status int
	Code   string
}

func (e *HTTPError) Error() string { return "transfer failed" }

var ErrInvalidParams = errors.New("invalid transfer parameters")

type TransferRegistry struct {
	mu    sync.RWMutex
	kinds map[string]TransferKind
	cfg   *config.AppConfig
}

func NewRegistry(cfg *config.AppConfig) *TransferRegistry {
	return &TransferRegistry{cfg: cfg, kinds: make(map[string]TransferKind)}
}
func validDomain(d string) bool       { return d == "pim" || d == "knowledge" || d == "home" || d == "ops" }
func key(service, kind string) string { return service + "/" + kind }
func (r *TransferRegistry) Register(k TransferKind) error {
	if !namePattern.MatchString(k.Service) || !namePattern.MatchString(k.Kind) || !validDomain(k.Domain) || (k.Upload == nil && k.Download == nil) || k.MaxBytes < 0 {
		return ErrInvalidParams
	}
	if k.MaxBytes == 0 {
		k.MaxBytes = DefaultMaxBytes
	}
	if k.ContentTypes != nil && len(k.ContentTypes) == 0 {
		return ErrInvalidParams
	}
	k.ContentTypes = append([]string(nil), k.ContentTypes...)
	for i, p := range k.ContentTypes {
		p = strings.ToLower(p)
		if !typePattern.MatchString(p) {
			return ErrInvalidParams
		}
		k.ContentTypes[i] = p
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.kinds == nil {
		r.kinds = make(map[string]TransferKind)
	}
	r.kinds[key(k.Service, k.Kind)] = k
	return nil
}
func (r *TransferRegistry) Unregister(service, kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.kinds, key(service, kind))
}
func (r *TransferRegistry) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.kinds = make(map[string]TransferKind)
}
func (r *TransferRegistry) Get(service, kind string) (TransferKind, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	k, ok := r.kinds[key(service, kind)]
	k.ContentTypes = append([]string(nil), k.ContentTypes...)
	return k, ok
}
func (r *TransferRegistry) TransferInfo(service, kind string, params map[string]string) (map[string]any, error) {
	k, ok := r.Get(service, kind)
	if !ok {
		return nil, ErrInvalidParams
	}
	names := make([]string, 0, len(params))
	docs := make(map[string]string, len(params))
	for n, v := range params {
		names = append(names, n)
		docs[n] = v
	}
	sort.Strings(names)
	contentTypes := k.ContentTypes
	if contentTypes == nil {
		contentTypes = []string{"any well-formed media type"}
	}
	return map[string]any{
		"endpoint":        "/mcp/" + k.Domain + "/transfer/" + service + "/" + kind,
		"authentication":  "same Bearer key and identity as this MCP connection",
		"required_params": names,
		"params":          docs,
		"download":        map[string]any{"method": "GET", "available": k.Download != nil, "optional_headers": []string{"Range", "If-Match"}},
		"upload": map[string]any{
			"method": "PUT", "available": k.Upload != nil, "body": "raw bytes",
			"filename":         "filename query param or X-File-Name header (optional)",
			"max_upload_bytes": k.MaxBytes, "content_types": contentTypes,
			"require_precondition": k.RequirePrecondition,
		},
		"agent_client": fmt.Sprintf("ilnmors-mcp-file --url <MCP-origin> upload --service %s --kind %s --domain %s [--param name=value] <local-file>, or download --service %s --kind %s --domain %s [--param name=value] <local-file>", service, kind, k.Domain, service, kind, k.Domain),
	}, nil
}
func failure(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": code})
}
func handlerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, mcpproto.ErrPermissionDenied):
		failure(w, 403, "forbidden")
	case errors.Is(err, ErrInvalidParams):
		failure(w, 400, "invalid_params")
	default:
		var e *HTTPError
		if errors.As(err, &e) && e.Status >= 400 && e.Status <= 599 {
			code := e.Code
			if !namePattern.MatchString(code) {
				code = "transfer_failed"
			}
			failure(w, e.Status, code)
		} else {
			failure(w, 502, "transfer_failed")
		}
	}
}
func (r *TransferRegistry) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	parts := strings.Split(strings.Trim(q.URL.Path, "/"), "/")
	if len(parts) != 5 || parts[0] != "mcp" || parts[2] != "transfer" {
		failure(w, 404, "not_found")
		return
	}
	if q.Method != http.MethodGet && q.Method != http.MethodPut {
		w.Header().Set("Allow", "GET, PUT")
		failure(w, 405, "method_not_allowed")
		return
	}
	u := mcpproto.FromContext(q.Context())
	forwarded := strings.ToLower(strings.TrimSpace(q.Header.Get("X-Client-User-Email")))
	if u.AuthVia == mcpproto.AuthViaAPIKeyPersonal && forwarded != "" && forwarded != u.NormalizedEmail() {
		failure(w, 403, "identity_mismatch")
		return
	}
	required := "read"
	if q.Method == http.MethodPut {
		required = "write"
	}
	if !u.HasDomain(parts[1]) || (!u.HasScope(required) && !u.HasScope("write")) || (parts[1] == "ops" && !u.IsAdmin()) {
		failure(w, 403, "forbidden")
		return
	}
	k, ok := r.Get(parts[3], parts[4])
	if !ok || k.Domain != parts[1] || (q.Method == http.MethodGet && k.Download == nil) || (q.Method == http.MethodPut && k.Upload == nil) {
		failure(w, 404, "not_found")
		return
	}
	params := make(map[string]string)
	for n, v := range q.URL.Query() {
		if len(v) > 0 {
			params[n] = v[len(v)-1]
		}
	}
	if q.Method == http.MethodPut {
		r.upload(w, q, k, u, params)
	} else {
		r.download(w, q, k, u, params)
	}
}
func safeFilename(raw string) string {
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return ""
	}
	decoded = strings.ReplaceAll(decoded, "\\", "/")
	if i := strings.LastIndex(decoded, "/"); i >= 0 {
		decoded = decoded[i+1:]
	}
	decoded = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, decoded)
	decoded = strings.TrimLeft(strings.TrimSpace(decoded), ".")
	chars := []rune(decoded)
	if len(chars) > 255 {
		decoded = string(chars[:255])
	}
	return decoded
}
func allowedType(media string, patterns []string) bool {
	if patterns == nil {
		return true
	}
	for _, p := range patterns {
		if media == p || strings.HasSuffix(p, "/*") && strings.HasPrefix(media, strings.TrimSuffix(p, "*")) {
			return true
		}
	}
	return false
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
func (r *TransferRegistry) upload(w http.ResponseWriter, q *http.Request, k TransferKind, u mcpproto.RequestUser, p map[string]string) {
	match, create := q.Header.Get("If-Match"), q.Header.Get("If-None-Match")
	if k.RequirePrecondition || match != "" || create != "" {
		if !((create == "*" && match == "") || (etagPattern.MatchString(match) && create == "")) {
			failure(w, 428, "precondition_required")
			return
		}
	}
	media := strings.ToLower(strings.TrimSpace(strings.SplitN(q.Header.Get("Content-Type"), ";", 2)[0]))
	if media == "" {
		media = "application/octet-stream"
	}
	if !mediaPattern.MatchString(media) {
		failure(w, 400, "invalid_content_type")
		return
	}
	if !allowedType(media, k.ContentTypes) {
		failure(w, 415, "unsupported_media_type")
		return
	}
	declared := q.ContentLength
	if raw := q.Header.Get("Content-Length"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 || strings.Trim(raw, "0123456789") != "" {
			failure(w, 413, "invalid_or_excessive_length")
			return
		}
		declared = n
	}
	if declared > k.MaxBytes {
		failure(w, 413, "invalid_or_excessive_length")
		return
	}
	// Explicit /tmp ignores TMPDIR, which may point inside the backed-up workspace.
	spool, err := os.CreateTemp("/tmp", "ilnmors-transfer-*")
	if err != nil {
		failure(w, 502, "transfer_failed")
		return
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	digest := sha256.New()
	limited := io.LimitReader(contextReader{q.Context(), q.Body}, k.MaxBytes)
	n, err := io.CopyBuffer(io.MultiWriter(spool, digest), limited, make([]byte, 65536))
	if err != nil {
		failure(w, 400, "invalid_body")
		return
	}
	more, readErr := io.CopyN(io.Discard, contextReader{q.Context(), q.Body}, 1)
	if more > 0 {
		failure(w, 413, "payload_too_large")
		return
	}
	if readErr != nil && readErr != io.EOF {
		failure(w, 400, "invalid_body")
		return
	}
	if declared >= 0 && n != declared {
		failure(w, 400, "length_mismatch")
		return
	}
	if _, err = spool.Seek(0, 0); err != nil {
		failure(w, 502, "transfer_failed")
		return
	}
	filename := q.Header.Get("X-File-Name")
	if _, ok := q.Header["X-File-Name"]; !ok {
		filename = p["filename"]
	}
	result, err := k.Upload(q.Context(), UploadRequest{Config: r.cfg, User: u, Params: p, Filename: safeFilename(filename), ContentType: media, Size: n, SHA256: hex.EncodeToString(digest.Sum(nil)), Body: contextReader{q.Context(), spool}, IfMatch: match, IfNoneMatch: create})
	if err != nil {
		handlerError(w, err)
		return
	}
	if result == nil {
		failure(w, 502, "transfer_failed")
		return
	}
	payload := make(map[string]any, len(result)+1)
	for key, value := range result {
		payload[key] = value
	}
	if _, ok := payload["ok"]; !ok {
		payload["ok"] = true
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		failure(w, 502, "transfer_failed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(encoded)
}

// parseRange accepts one byte range including open-ended and suffix ranges.
func parseRange(raw string, size int64) (int64, int64, error) {
	if !strings.HasPrefix(raw, "bytes=") || strings.Contains(raw, ",") {
		return 0, 0, ErrInvalidParams
	}
	parts := strings.Split(strings.TrimPrefix(raw, "bytes="), "-")
	if len(parts) != 2 || (parts[0] == "" && parts[1] == "") {
		return 0, 0, ErrInvalidParams
	}
	start, end := int64(0), size-1
	parse := func(s string) (int64, error) {
		if s == "" || strings.Trim(s, "0123456789") != "" {
			return 0, ErrInvalidParams
		}
		return strconv.ParseInt(s, 10, 64)
	}
	if parts[0] == "" {
		suffix, err := parse(parts[1])
		if err != nil || suffix <= 0 || size <= 0 {
			return 0, 0, ErrInvalidParams
		}
		if suffix < size {
			start = size - suffix
		}
	} else {
		var err error
		start, err = parse(parts[0])
		if err != nil {
			return 0, 0, err
		}
		if parts[1] != "" {
			end, err = parse(parts[1])
			if err != nil {
				return 0, 0, err
			}
		}
		if size >= 0 && end >= size {
			end = size - 1
		}
	}
	if start < 0 || end < start || (size >= 0 && start >= size) {
		return 0, 0, ErrInvalidParams
	}
	return start, end, nil
}
func cleanHeader(v string) bool {
	return v != "" && strings.IndexFunc(v, func(r rune) bool { return r < 32 || r == 127 }) < 0
}

// A comma can occur inside an opaque ETag, so strings.Split is insufficient.
func matchesETag(condition, current string) bool {
	condition = strings.TrimSpace(condition)
	if condition == "*" {
		return true
	}
	if !etagPattern.MatchString(current) {
		return false
	}
	matched := false
	for condition != "" {
		weak := strings.HasPrefix(condition, "W/")
		if weak {
			condition = condition[2:]
		}
		if !strings.HasPrefix(condition, `"`) {
			return false
		}
		end := strings.IndexByte(condition[1:], '"')
		if end < 0 {
			return false
		}
		end += 2
		tag := condition[:end]
		if !etagPattern.MatchString(tag) {
			return false
		}
		if !weak && tag == current {
			matched = true
		}
		condition = strings.TrimSpace(condition[end:])
		if condition == "" {
			return matched
		}
		if condition[0] != ',' {
			return false
		}
		condition = strings.TrimSpace(condition[1:])
		if condition == "" {
			return false
		}
	}
	return false
}

func (r *TransferRegistry) download(w http.ResponseWriter, q *http.Request, k TransferKind, u mcpproto.RequestUser, p map[string]string) {
	rawRange := q.Header.Get("Range")
	if rawRange != "" {
		if _, _, err := parseRange(rawRange, 1<<62); err != nil {
			failure(w, 400, "invalid_range")
			return
		}
	}
	result, err := k.Download(q.Context(), DownloadRequest{Config: r.cfg, User: u, Params: p, Range: rawRange, IfMatch: q.Header.Get("If-Match")})
	if result != nil && result.Body != nil {
		defer result.Body.Close()
	}
	if err != nil {
		handlerError(w, err)
		return
	}
	if result == nil || result.Body == nil {
		failure(w, 502, "transfer_failed")
		return
	}
	status := result.Status
	if status == 0 {
		status = 200
	}
	if status != 200 && status != 206 {
		if status < 400 || status > 599 {
			status = 502
		}
		failure(w, status, "download_failed")
		return
	}
	if match := q.Header.Get("If-Match"); match != "" && !matchesETag(match, result.Headers.Get("ETag")) {
		failure(w, 412, "precondition_failed")
		return
	}
	var body io.Reader = contextReader{q.Context(), result.Body}
	length := int64(-1)
	if result.ContentLength != nil {
		length = *result.ContentLength
	}
	headers := make(http.Header)
	for _, n := range []string{"ETag", "Content-Range", "Accept-Ranges", "Last-Modified"} {
		if v := result.Headers.Get(n); cleanHeader(v) {
			headers.Set(n, v)
		}
	}
	if rawRange != "" && status == 200 {
		if length < 0 {
			failure(w, 502, "range_not_supported")
			return
		}
		start, end, err := parseRange(rawRange, length)
		if err != nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", length))
			failure(w, 416, "range_not_satisfiable")
			return
		}
		if _, err = io.CopyN(io.Discard, body, start); err != nil {
			failure(w, 502, "transfer_failed")
			return
		}
		headers.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, length))
		headers.Set("Accept-Ranges", "bytes")
		length = end - start + 1
		body = io.LimitReader(body, length)
		status = 206
	}
	media := result.ContentType
	if !mediaPattern.MatchString(media) {
		media = "application/octet-stream"
	}
	headers.Set("Content-Type", media)
	headers.Set("Cache-Control", "no-store")
	headers.Set("X-Content-Type-Options", "nosniff")
	disposition := "attachment"
	if filename := safeFilename(result.Filename); filename != "" {
		disposition += "; filename*=UTF-8''" + strings.ReplaceAll(url.PathEscape(filename), "+", "%2B")
	}
	headers.Set("Content-Disposition", disposition)
	if length >= 0 {
		headers.Set("Content-Length", strconv.FormatInt(length, 10))
		body = io.LimitReader(body, length)
	}
	for n, vs := range headers {
		w.Header()[n] = vs
	}
	w.WriteHeader(status)
	n, err := io.CopyBuffer(w, body, make([]byte, 65536))
	if err != nil || (length >= 0 && n != length) {
		panic(http.ErrAbortHandler)
	}
}
