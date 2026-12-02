// Command ilnmors-mcp-file streams files through MCP byte-transfer endpoints.
package main

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var etagRE = regexp.MustCompile(`^"[^"\r\n]+"$`)
var rangeRE = regexp.MustCompile(`^bytes=(?:[0-9]+-[0-9]*|-[0-9]+)$`)
var domains = []string{"pim", "knowledge", "home", "ops"}

type usageError string

func (e usageError) Error() string { return string(e) }

type options struct {
	command, base, keyFile, service, kind, domain, filename, etag, byteRange, ca string
	paths, params                                                                []string
	overwrite                                                                    bool
}

func parse(args []string) (options, error) {
	var o options
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			o.paths = append(o.paths, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") {
			if o.command == "" {
				if a != "upload" && a != "download" {
					return o, usageError("Expected upload or download.")
				}
				o.command = a
			} else {
				o.paths = append(o.paths, a)
			}
			continue
		}
		key, value, has := strings.Cut(a, "=")
		if key == "--overwrite" && o.command == "download" && !has {
			o.overwrite = true
			continue
		}
		var dst *string
		switch key {
		case "--url":
			dst = &o.base
		case "--key-file":
			dst = &o.keyFile
		case "--ca-bundle":
			dst = &o.ca
		case "--service":
			dst = &o.service
		case "--kind":
			dst = &o.kind
		case "--domain":
			dst = &o.domain
		case "--filename":
			if o.command == "upload" {
				dst = &o.filename
			}
		case "--etag":
			if o.command == "upload" {
				dst = &o.etag
			}
		case "--range":
			if o.command == "download" {
				dst = &o.byteRange
			}
		case "--param":
		default:
			return o, usageError("Unknown option.")
		}
		if dst == nil && key != "--param" {
			return o, usageError("Invalid option for this command.")
		}
		if !has {
			i++
			if i >= len(args) {
				return o, usageError("Option requires a value.")
			}
			value = args[i]
		}
		if key == "--param" {
			o.params = append(o.params, value)
		} else {
			*dst = value
		}
	}
	if o.command == "" || o.base == "" {
		return o, usageError("--url and a command are required.")
	}
	if o.domain != "" && !contains(domains, o.domain) {
		return o, usageError("Invalid transfer domain name.")
	}
	if (o.service == "") != (o.kind == "") {
		return o, errors.New("--service and --kind are required together.")
	}
	if o.service != "" {
		if len(o.paths) != 1 {
			return o, fmt.Errorf("Generic %s takes exactly one local file.", o.command)
		}
	} else {
		if o.domain != "" || len(o.params) > 0 || o.filename != "" {
			return o, errors.New("--domain, --param and --filename require --service and --kind.")
		}
		if len(o.paths) != 2 {
			if o.command == "upload" {
				return o, errors.New("Upload takes a local file and a remote path.")
			}
			return o, errors.New("Download takes a remote path and a local file.")
		}
	}
	if o.etag != "" && !etagRE.MatchString(o.etag) {
		return o, errors.New("A current strong ETag is required for replacement.")
	}
	if o.byteRange != "" && !rangeRE.MatchString(o.byteRange) {
		return o, errors.New("Invalid byte Range; use bytes=start-end.")
	}
	return o, nil
}
func contains(items []string, s string) bool {
	for _, v := range items {
		if v == s {
			return true
		}
	}
	return false
}
func remotePath(s string) (string, error) {
	bad := func() (string, error) { return "", errors.New("Invalid remote path.") }
	s = strings.TrimSpace(s)
	if s == "" || utf8.RuneCountInString(s) > 2048 || regexp.MustCompile(`(?i)%(2f|5c)`).MatchString(s) {
		return bad()
	}
	for i := 0; i < 5; i++ {
		n, e := url.PathUnescape(s)
		if e != nil {
			return bad()
		}
		if n == s {
			break
		}
		s = n
	}
	n, e := url.PathUnescape(s)
	if e != nil || n != s {
		return bad()
	}
	if strings.Contains(s, "://") || strings.HasPrefix(s, "//") || strings.ContainsAny(s, "?#\\") {
		return bad()
	}
	for _, c := range s {
		if c < 32 || c == 127 {
			return bad()
		}
	}
	s = strings.TrimLeft(s, "/")
	for _, p := range strings.Split(s, "/") {
		if p == "" || p == "." || p == ".." {
			return bad()
		}
	}
	return s, nil
}
func origin(s string) (string, error) {
	u, e := url.Parse(s)
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("Invalid MCP base URL; use HTTPS or a local/internal HTTP URL without credentials, query, or fragment.")
	}
	h := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	local := h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".internal")
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		local = true
	}
	if u.Scheme == "http" && !local {
		return "", errors.New("Invalid MCP base URL; use HTTPS or a local/internal HTTP URL without credentials, query, or fragment.")
	}
	return strings.TrimSuffix(strings.TrimRight(u.String(), "/"), "/mcp/pim"), nil
}
func endpoint(o options, domain string) (string, string, error) {
	base, e := origin(o.base)
	if e != nil {
		return "", "", e
	}
	if o.service == "" {
		remote := o.paths[1]
		if o.command == "download" {
			remote = o.paths[0]
		}
		p, e := remotePath(remote)
		if e != nil {
			return "", "", e
		}
		parts := strings.Split(p, "/")
		for i := range parts {
			parts[i] = url.PathEscape(parts[i])
		}
		return base + "/mcp/pim/files/" + strings.Join(parts, "/"), p, nil
	}
	for _, v := range []string{domain, o.service, o.kind} {
		if !nameRE.MatchString(v) {
			return "", "", errors.New("Invalid transfer name.")
		}
	}
	var params []string
	for _, item := range o.params {
		k, v, ok := strings.Cut(item, "=")
		k = strings.TrimSpace(k)
		if !ok || !nameRE.MatchString(k) || utf8.RuneCountInString(v) > 2048 {
			return "", "", errors.New("Invalid --param; use name=value.")
		}
		params = append(params, url.QueryEscape(k)+"="+url.QueryEscape(v))
	}
	q := strings.Join(params, "&")
	if len(q) > 8192 {
		return "", "", errors.New("Transfer parameters are too long.")
	}
	ep := base + "/mcp/" + domain + "/transfer/" + o.service + "/" + o.kind
	if q != "" {
		ep += "?" + q
	}
	return ep, "", nil
}
func readKey(path string) (string, error) {
	if path == "" {
		return os.Getenv("ILNMORS_MCP_ACCESS_KEY"), nil
	}
	fd, e := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if e != nil {
		return "", errors.New("Unable to read key file.")
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
		return "", errors.New("Key file must be a regular file with mode 0600.")
	}
	b, e := io.ReadAll(io.LimitReader(f, 4097))
	if e != nil || !utf8.Valid(b) {
		return "", errors.New("Unable to read key file.")
	}
	if len(b) > 4096 {
		return "", errors.New("Key file is too large.")
	}
	return string(b), nil
}
func headers(o options) (http.Header, error) {
	k, e := readKey(o.keyFile)
	if e != nil {
		return nil, e
	}
	k = strings.TrimSpace(k)
	if k == "" || strings.ContainsAny(k, "\r\n") {
		return nil, errors.New("Set ILNMORS_MCP_ACCESS_KEY or provide --key-file.")
	}
	h := http.Header{"Authorization": []string{"Bearer " + k}}
	for env, name := range map[string]string{"ILNMORS_MCP_USER_EMAIL": "X-Client-User-Email", "ILNMORS_MCP_USER_ROLE": "X-Client-User-Role"} {
		if v, ok := os.LookupEnv(env); ok {
			if utf8.RuneCountInString(v) > 320 || strings.ContainsAny(v, "\r\n") {
				return nil, errors.New("Invalid forwarded identity header.")
			}
			h.Set(name, v)
		}
	}
	if o.byteRange != "" {
		h.Set("Range", o.byteRange)
	}
	return h, nil
}
func client(o options) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableCompression = true
	ca := o.ca
	if ca == "" {
		ca = os.Getenv("SSL_CERT_FILE")
	}
	if ca != "" {
		b, e := os.ReadFile(ca)
		if e != nil {
			return nil, errors.New("Unable to load CA bundle.")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(b) {
			return nil, errors.New("Unable to load CA bundle.")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: tr, Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}
func upload(c *http.Client, ep, local string, h http.Header, etag string, generic bool) (int, map[string]any, error) {
	f, e := os.Open(local)
	if e != nil {
		return 0, nil, errors.New("Unable to open local file.")
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() {
		return 0, nil, errors.New("Local upload source must be a regular file.")
	}
	hash := sha256.New()
	size, e := io.Copy(hash, f)
	if e != nil {
		return 0, nil, errors.New("Unable to read local file.")
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	if _, e = f.Seek(0, 0); e != nil {
		return 0, nil, errors.New("Unable to read local file.")
	}
	sent := sha256.New()
	counter := &countReader{Reader: io.TeeReader(f, sent)}
	req, e := http.NewRequest("PUT", ep, counter)
	if e != nil {
		return 0, nil, errors.New("Invalid upload endpoint.")
	}
	req.ContentLength = size
	req.Header = h.Clone()
	ct := mime.TypeByExtension(filepath.Ext(local))
	if ct == "" {
		ct = "application/octet-stream"
	}
	req.Header.Set("Content-Type", ct)
	if etag != "" {
		req.Header.Set("If-Match", etag)
	} else {
		req.Header.Set("If-None-Match", "*")
	}
	r, e := c.Do(req)
	if e != nil {
		return 0, nil, errors.New("Upload failed while connecting or transferring.")
	}
	defer r.Body.Close()
	b, e := io.ReadAll(io.LimitReader(r.Body, 4097))
	var data map[string]any
	if e != nil || len(b) > 4096 || json.Unmarshal(b, &data) != nil {
		data = nil
	}
	if r.StatusCode != 200 && r.StatusCode != 201 {
		return r.StatusCode, nil, nil
	}
	if counter.n != size || hex.EncodeToString(sent.Sum(nil)) != sum {
		return 0, nil, errors.New("Local file changed during upload; server response was not accepted.")
	}
	if data == nil || data["ok"] != true {
		return 0, nil, errors.New("Upload response was not accepted.")
	}
	if !generic {
		_, ok := data["etag"].(string)
		if data["bytes"] != float64(size) || data["sha256"] != sum || (data["etag"] != nil && !ok) {
			return 0, nil, errors.New("Upload response did not match the transferred file.")
		}
	}
	result := map[string]any{"bytes": size, "sha256": sum}
	if generic {
		for k, v := range data {
			if k != "ok" && k != "bytes" && k != "sha256" && k != "operation" && k != "service" && k != "kind" && k != "domain" {
				result[k] = v
			}
		}
	} else {
		result["etag"] = data["etag"]
	}
	return r.StatusCode, result, nil
}

type countReader struct {
	io.Reader
	n int64
}

func (r *countReader) Read(b []byte) (int, error) {
	n, e := r.Reader.Read(b)
	r.n += int64(n)
	return n, e
}
func download(c *http.Client, ep, local string, h http.Header, overwrite bool) (int, map[string]any, error) {
	f, e := os.CreateTemp(filepath.Dir(local), ".mcp-download-")
	if e != nil {
		return 0, nil, errors.New("Local destination directory does not exist.")
	}
	temp := f.Name()
	defer os.Remove(temp)
	defer f.Close()
	req, e := http.NewRequest("GET", ep, nil)
	if e != nil {
		return 0, nil, errors.New("Invalid download endpoint.")
	}
	req.Header = h.Clone()
	req.Header.Set("Accept-Encoding", "identity")
	r, e := c.Do(req)
	if e != nil {
		return 0, nil, errors.New("Download failed while connecting or transferring.")
	}
	defer r.Body.Close()
	if r.StatusCode != 200 && !(h.Get("Range") != "" && r.StatusCode == 206) {
		return r.StatusCode, nil, nil
	}
	if enc := r.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
		return 0, nil, errors.New("Download response was unexpectedly encoded.")
	}
	if r.StatusCode == 206 {
		if e := validateContentRange(h.Get("Range"), r.Header.Get("Content-Range"), r.ContentLength); e != nil {
			return 0, nil, e
		}
	}
	hash := sha256.New()
	n, e := io.Copy(io.MultiWriter(f, hash), r.Body)
	if e != nil {
		return 0, nil, errors.New("Download failed while connecting or transferring.")
	}
	if r.ContentLength >= 0 && n != r.ContentLength {
		return 0, nil, errors.New("Download length did not match the server response.")
	}
	// Chunked partial responses also must match the advertised range length.
	if r.StatusCode == http.StatusPartialContent {
		if e := validateContentRange(h.Get("Range"), r.Header.Get("Content-Range"), n); e != nil {
			return 0, nil, e
		}
	}
	if e = f.Sync(); e == nil {
		e = f.Close()
	}
	if e != nil {
		return 0, nil, errors.New("Unable to publish the downloaded file.")
	}
	if overwrite {
		e = os.Rename(temp, local)
	} else {
		e = os.Link(temp, local)
	}
	if errors.Is(e, os.ErrExist) {
		return 0, nil, errors.New("Local destination already exists; use --overwrite to replace it.")
	}
	if e != nil {
		return 0, nil, errors.New("Unable to publish the downloaded file.")
	}
	var etag any
	if v := r.Header.Get("ETag"); v != "" {
		etag = v
	}
	return r.StatusCode, map[string]any{"bytes": n, "sha256": hex.EncodeToString(hash.Sum(nil)), "etag": etag, "local_path": filepath.Clean(local)}, nil
}
func validateContentRange(request, value string, length int64) error {
	fail := errors.New("Download returned an invalid Content-Range.")
	re := regexp.MustCompile(`^bytes ([0-9]+)-([0-9]+)/([0-9]+)$`)
	m := re.FindStringSubmatch(value)
	if m == nil {
		return fail
	}
	start, e1 := strconv.ParseInt(m[1], 10, 64)
	end, e2 := strconv.ParseInt(m[2], 10, 64)
	total, e3 := strconv.ParseInt(m[3], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || end < start || total <= end || (length >= 0 && length != end-start+1) {
		return fail
	}
	a, b, _ := strings.Cut(strings.TrimPrefix(request, "bytes="), "-")
	if a == "" {
		n, e := strconv.ParseInt(b, 10, 64)
		if e != nil || n <= 0 || end != total-1 || start != max(int64(0), total-n) {
			return fail
		}
	} else {
		n, e := strconv.ParseInt(a, 10, 64)
		if e != nil || n != start {
			return fail
		}
		want := total - 1
		if b != "" {
			n, e = strconv.ParseInt(b, 10, 64)
			if e != nil {
				return fail
			}
			want = min(n, want)
		}
		if end != want {
			return fail
		}
	}
	return nil
}
func execute(o options) (map[string]any, error) {
	h, e := headers(o)
	if e != nil {
		return nil, e
	}
	c, e := client(o)
	if e != nil {
		return nil, e
	}
	defer c.CloseIdleConnections()
	ds := []string{"pim"}
	if o.service != "" {
		ds = domains
		if o.domain != "" {
			ds = []string{o.domain}
		}
	}
	for i, d := range ds {
		ep, p, e := endpoint(o, d)
		if e != nil {
			return nil, e
		}
		var status int
		var result map[string]any
		local := o.paths[0]
		if o.command == "download" && o.service == "" {
			local = o.paths[1]
		}
		if o.command == "upload" {
			if o.service != "" {
				name := o.filename
				if name == "" {
					name = filepath.Base(local)
				}
				h.Set("X-File-Name", strings.ReplaceAll(url.QueryEscape(name), "+", "%20"))
			}
			status, result, e = upload(c, ep, local, h, o.etag, o.service != "")
		} else {
			status, result, e = download(c, ep, local, h, o.overwrite)
		}
		if e != nil {
			return nil, e
		}
		if status == 404 && i < len(ds)-1 {
			continue
		}
		if result == nil {
			return nil, fmt.Errorf("%s failed (HTTP %d).", strings.ToUpper(o.command[:1])+o.command[1:], status)
		}
		result["operation"] = o.command
		if o.service != "" {
			result["service"] = o.service
			result["kind"] = o.kind
			result["domain"] = d
		} else {
			result["path"] = "/" + p
		}
		return result, nil
	}
	return nil, errors.New("Transfer failed.")
}
func run(args []string, out, errOut io.Writer) int {
	for _, a := range args {
		if a == "--help" || a == "-h" {
			fmt.Fprintln(out, "Usage: ilnmors-mcp-file --url URL [--key-file FILE] [--ca-bundle FILE] upload|download PATH [PATH] [--service S --kind K --domain D --param NAME=VALUE] [--filename NAME] [--etag ETAG] [--overwrite] [--range bytes=start-end]")
			return 0
		}
	}
	o, e := parse(args)
	if e != nil {
		fmt.Fprintln(errOut, "Error:", e)
		var usage usageError
		if errors.As(e, &usage) {
			return 2
		}
		return 1
	}
	result, e := execute(o)
	if e != nil {
		fmt.Fprintln(errOut, "Error:", e)
		return 1
	}
	if e = json.NewEncoder(out).Encode(result); e != nil {
		return 1
	}
	return 0
}
func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }
