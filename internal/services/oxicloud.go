package services

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/limits"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
)

// OxiCloud adapter: CalDAV, CardDAV, WebDAV, and share-link/trash REST
// coverage, ported from ilnmors_mcp.services.oxicloud and the OxiCloud part of
// ilnmors_mcp.file_transfer.

const (
	oxiCloudMaxPathChars         = 2048
	oxiCloudMaxResourceNameChars = 128
	oxiCloudMaxFieldChars        = 4096
	oxiCloudMaxEtagChars         = 512

	oxiCloudSearchMaxDepth       = 8
	oxiCloudSearchMaxDirectories = 200
	oxiCloudSearchMaxEntries     = 5000
	oxiCloudSearchMaxOffset      = 1000
	oxiCloudSearchMaxLimit       = 100

	oxiCloudMaxByteOffset      = 2_000_000_000
	oxiCloudMaxBinaryChunk     = 4096
	oxiCloudDefaultBinaryChunk = 3072
	oxiCloudTransferDefaultMax = int64(512 * 1024 * 1024)
	oxiCloudDefaultWebDAVMax   = 524288
	oxiCloudDefaultWebDAVPath  = "/webdav"
	oxiCloudDefaultCalDAVPath  = "/caldav"
	oxiCloudDefaultCardDAVPath = "/carddav"
	oxiCloudPropfindBody       = `<?xml version="1.0" encoding="utf-8" ?>
<d:propfind xmlns:d="DAV:">
  <d:prop><d:displayname/><d:resourcetype/><d:getcontentlength/><d:getlastmodified/><d:getcontenttype/><d:getetag/></d:prop>
</d:propfind>`
	oxiCloudDiscoveryPropfindBody = `<?xml version="1.0" encoding="utf-8" ?>
<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:prop><d:displayname/><d:resourcetype/><d:getetag/></d:prop>
</d:propfind>`
	oxiCloudCalendarQueryBody = `<?xml version="1.0" encoding="utf-8" ?>
<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop><d:getetag/><c:calendar-data/></d:prop>
  <c:filter><c:comp-filter name="VCALENDAR"><c:comp-filter name="VEVENT"/></c:comp-filter></c:filter>
</c:calendar-query>`
	oxiCloudAddressbookQueryBody = `<?xml version="1.0" encoding="utf-8" ?>
<card:addressbook-query xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:prop><d:getetag/><card:address-data/></d:prop>
</card:addressbook-query>`
)

var oxiCloudRedirectStatuses = map[int]bool{301: true, 302: true, 303: true, 307: true, 308: true}

var (
	oxiCloudResourceNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	oxiCloudDateOnlyRE     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	oxiCloudCollectionIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,127}$`)
	oxiCloudMimeTypeRE     = regexp.MustCompile(`^[A-Za-z0-9!#$&^_.+\-]+/[A-Za-z0-9!#$&^_.+\-]+$`)
	oxiCloudStrongEtagRE   = regexp.MustCompile(`^"[\x21\x23-\x7e]*"$`)
	oxiCloudContentRangeRE = regexp.MustCompile(`(?i)^bytes\s+(?:(\d+)-(\d+)|\*)/(\d+|\*)$`)
	oxiCloudEventRangeRE   = regexp.MustCompile(`^(\d{4})(\d{2})(\d{2})`)
	oxiCloudFNPropertyRE   = regexp.MustCompile(`(?mi)^FN(?:;[^:\r\n]*)?:`)
	oxiCloudUUIDPlainRE    = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	oxiCloudUUIDDashedRE   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	oxiCloudEpochSecondsRE = regexp.MustCompile(`^\d+$`)
)

// ---------------------------------------------------------------------------
// Small text/path helpers
// ---------------------------------------------------------------------------

// oxiCloudQuote percent-encodes like urllib.parse.quote(value, safe=safe).
func oxiCloudQuote(value, safe string) string {
	const hexDigits = "0123456789ABCDEF"
	var builder strings.Builder
	for i := 0; i < len(value); i++ {
		ch := value[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') ||
			ch == '_' || ch == '.' || ch == '-' || ch == '~' ||
			(safe != "" && strings.IndexByte(safe, ch) >= 0) {
			builder.WriteByte(ch)
			continue
		}
		builder.WriteByte('%')
		builder.WriteByte(hexDigits[ch>>4])
		builder.WriteByte(hexDigits[ch&0x0f])
	}
	return builder.String()
}

func oxiCloudHexValue(ch byte) (byte, bool) {
	switch {
	case ch >= '0' && ch <= '9':
		return ch - '0', true
	case ch >= 'a' && ch <= 'f':
		return ch - 'a' + 10, true
	case ch >= 'A' && ch <= 'F':
		return ch - 'A' + 10, true
	}
	return 0, false
}

// oxiCloudUnquote mirrors urllib.parse.unquote: valid %XX escapes decode and
// malformed ones are left unchanged instead of failing.
func oxiCloudUnquote(value string) string {
	if !strings.Contains(value, "%") {
		return value
	}
	var builder strings.Builder
	builder.Grow(len(value))
	for i := 0; i < len(value); i++ {
		if value[i] == '%' && i+2 < len(value) {
			high, okHigh := oxiCloudHexValue(value[i+1])
			low, okLow := oxiCloudHexValue(value[i+2])
			if okHigh && okLow {
				builder.WriteByte(high<<4 | low)
				i += 2
				continue
			}
		}
		builder.WriteByte(value[i])
	}
	return builder.String()
}

// oxiCloudEncodeTarget escapes only bytes that cannot appear literally in a
// URL path; already percent-encoded DAV targets stay untouched.
func oxiCloudEncodeTarget(target string) string {
	var builder strings.Builder
	for i := 0; i < len(target); i++ {
		ch := target[i]
		if ch <= 0x20 || ch == 0x7f || ch >= 0x80 ||
			ch == '"' || ch == '<' || ch == '>' || ch == '\\' ||
			ch == '^' || ch == '`' || ch == '{' || ch == '|' || ch == '}' {
			builder.WriteString(fmt.Sprintf("%%%02X", ch))
			continue
		}
		builder.WriteByte(ch)
	}
	return builder.String()
}

func oxiCloudHasControlChars(text string) bool {
	for _, ch := range text {
		if ch < 0x20 || ch == 0x7f {
			return true
		}
	}
	return false
}

func oxiCloudDirname(value string) string {
	if index := strings.LastIndexByte(value, '/'); index >= 0 {
		return value[:index]
	}
	return ""
}

func oxiCloudUUID4Hex() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		// crypto/rand failure is fatal for the tool; fall back to a time value
		// so the request still fails upstream instead of panicking.
		now := time.Now().UnixNano()
		for i := 0; i < 8; i++ {
			raw[i] = byte(now >> (8 * i))
			raw[8+i] = byte(now >> (8 * (7 - i)))
		}
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return hex.EncodeToString(raw[:])
}

func oxiCloudUUID4String() string {
	hexValue := oxiCloudUUID4Hex()
	return hexValue[0:8] + "-" + hexValue[8:12] + "-" + hexValue[12:16] + "-" + hexValue[16:20] + "-" + hexValue[20:]
}

func oxiCloudJSONIndent(value any) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return "null"
	}
	return strings.TrimSuffix(buffer.String(), "\n")
}

func oxiCloudStrOrEmpty(value any) string {
	if !Truthy(value) {
		return ""
	}
	return PyString(value)
}

func oxiCloudStringList(value any, key string) []string {
	array, _ := ArrayValue(value)
	out := make([]string, 0, len(array))
	for _, item := range array {
		object, ok := ObjectValue(item)
		if !ok {
			continue
		}
		if !Truthy(object[key]) {
			continue
		}
		out = append(out, PyString(object[key]))
	}
	return out
}

// ---------------------------------------------------------------------------
// DAV path validation
// ---------------------------------------------------------------------------

func oxiCloudDecodeDAVPath(value, field string) (string, error) {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return "", NewValueError("%s is required.", field)
	}
	if RuneLen(raw) > oxiCloudMaxPathChars {
		return "", NewValueError("%s exceeds %d characters.", field, oxiCloudMaxPathChars)
	}
	if strings.ContainsAny(raw, "\r\n\x00") {
		return "", NewValueError("%s contains forbidden control characters.", field)
	}
	if strings.Contains(raw, "://") || strings.HasPrefix(raw, "//") {
		return "", NewValueError("%s must be a DAV path, not an absolute URL.", field)
	}
	if strings.ContainsAny(raw, "?#") {
		return "", NewValueError("%s must not contain a query string or fragment.", field)
	}
	if strings.Contains(raw, `\`) {
		return "", NewValueError("%s must use forward slashes only.", field)
	}
	lowered := strings.ToLower(raw)
	if strings.Contains(lowered, "%2f") || strings.Contains(lowered, "%5c") {
		return "", NewValueError("%s must not contain percent-encoded path separators.", field)
	}

	decoded := raw
	for i := 0; i < 5; i++ {
		next := oxiCloudUnquote(decoded)
		if next == decoded {
			break
		}
		decoded = next
	}
	if strings.Contains(decoded, "://") || strings.HasPrefix(decoded, "//") {
		return "", NewValueError("%s must be a DAV path, not an absolute URL.", field)
	}
	if strings.ContainsAny(decoded, "?#") {
		return "", NewValueError("%s must not contain a query string or fragment.", field)
	}
	if strings.Contains(decoded, `\`) || oxiCloudHasControlChars(decoded) {
		return "", NewValueError("%s contains forbidden characters.", field)
	}
	for _, segment := range strings.Split(decoded, "/") {
		if segment == "." || segment == ".." {
			return "", NewValueError("%s contains path traversal segments.", field)
		}
	}
	return decoded, nil
}

func oxiCloudNormalizeDAVPath(value, field string) (string, error) {
	decoded, err := oxiCloudDecodeDAVPath(value, field)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(decoded, "/") {
		decoded = "/" + decoded
	}
	normalized := path.Clean(decoded)
	if strings.HasPrefix(normalized, "//") {
		return "", NewValueError("%s is invalid.", field)
	}
	if normalized == "/." {
		return "/", nil
	}
	return normalized, nil
}

// oxiCloudSafeRelPath mirrors _safe_rel_path: normalize and reject traversal.
func oxiCloudSafeRelPath(value string) (string, error) {
	cleaned := path.Clean("/" + strings.TrimSpace(value))
	if strings.HasPrefix(cleaned, "/..") || strings.Contains(cleaned, "/../") {
		return "", NewValueError("Invalid path traversal")
	}
	return strings.TrimLeft(cleaned, "/"), nil
}

// oxiCloudStrictRelPath mirrors _strict_rel_path for write targets.
func oxiCloudStrictRelPath(value string) (string, error) {
	decoded, err := oxiCloudDecodeDAVPath(value, "path")
	if err != nil {
		return "", err
	}
	rel := strings.TrimLeft(decoded, "/")
	normalized := path.Clean(rel)
	if normalized == "" || normalized == "." || normalized == ".." || strings.HasPrefix(normalized, "../") {
		return "", NewValueError("Invalid path traversal")
	}
	if strings.HasPrefix(normalized, "/") {
		return "", NewValueError("Invalid absolute path")
	}
	return normalized, nil
}

func oxiCloudRequireWithin(value, root, field string) (string, error) {
	rootNorm, err := oxiCloudNormalizeDAVPath(root, "configured DAV root")
	if err != nil {
		return "", err
	}
	rootNorm = strings.TrimRight(rootNorm, "/")
	normalized, err := oxiCloudNormalizeDAVPath(value, field)
	if err != nil {
		return "", err
	}
	if strings.TrimRight(normalized, "/") != rootNorm && !strings.HasPrefix(normalized, rootNorm+"/") {
		return "", NewValueError("%s is outside the configured DAV root %s/.", field, rootNorm)
	}
	return normalized, nil
}

func oxiCloudCollectionTarget(value, root, field string) (string, error) {
	normalized, err := oxiCloudRequireWithin(value, root, field)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(normalized, "/") + "/", nil
}

func oxiCloudResourceTarget(value, root, suffix, field string) (string, error) {
	normalized, err := oxiCloudRequireWithin(value, root, field)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimRight(normalized, "/")
	name := trimmed
	if index := strings.LastIndexByte(trimmed, '/'); index >= 0 {
		name = trimmed[index+1:]
	}
	if name == "" || name == "." || name == ".." {
		return "", NewValueError("%s must name a resource, not a collection.", field)
	}
	if !strings.HasSuffix(strings.ToLower(name), suffix) {
		return "", NewValueError("%s must end with %s.", field, suffix)
	}
	return normalized, nil
}

func oxiCloudUIDResourcePath(collection, uid, suffix, root string) (string, error) {
	if uid == "" || strings.ContainsAny(uid, "/\\\x00\r\n") {
		return "", NewValueError("uid must be a single safe DAV path segment.")
	}
	target := strings.TrimRight(collection, "/") + "/" + oxiCloudQuote(uid, "") + suffix
	return oxiCloudResourceTarget(target, root, suffix, "uid resource path")
}

func oxiCloudResourceName(value, suffix string) (string, error) {
	name := strings.TrimSpace(value)
	if name == "" {
		return oxiCloudUUID4Hex() + suffix, nil
	}
	if RuneLen(name) > oxiCloudMaxResourceNameChars || !oxiCloudResourceNameRE.MatchString(name) {
		return "", NewValueError("resource_name must be 1-%d characters of letters, digits, dot, underscore or hyphen.", oxiCloudMaxResourceNameChars)
	}
	if !strings.HasSuffix(strings.ToLower(name), suffix) {
		return "", NewValueError("resource_name must end with %s.", suffix)
	}
	return name, nil
}

func oxiCloudCollectionMutationTarget(value, root, username, field string) (string, error) {
	target, err := oxiCloudCollectionTarget(value, root, field)
	if err != nil {
		return "", err
	}
	target = strings.TrimRight(target, "/")
	serviceRoot, err := oxiCloudNormalizeDAVPath(root, "configured DAV root")
	if err != nil {
		return "", err
	}
	serviceRoot = strings.TrimRight(serviceRoot, "/")
	protected := map[string]bool{serviceRoot: true}
	if username != "" && !strings.Contains(username, "/") {
		protected[serviceRoot+"/"+strings.Trim(username, "/")] = true
	}
	if protected[target] {
		return "", NewValueError("%s is the protected DAV root %s/ and cannot be created, renamed or deleted.", field, target)
	}
	return target + "/", nil
}

func oxiCloudMutableWebDAVRel(value string) (string, error) {
	if strings.TrimSpace(strings.Trim(value, "/")) == "" {
		return "", NewValueError("The WebDAV root itself cannot be created, moved, copied or deleted.")
	}
	return oxiCloudStrictRelPath(value)
}

func oxiCloudServerHrefPath(href string) string {
	text := strings.TrimSpace(href)
	if strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://") {
		parsed, err := url.Parse(text)
		if err != nil || parsed.Path == "" {
			return "/"
		}
		return parsed.Path
	}
	return text
}

func oxiCloudDAVAbsoluteURL(baseURL, davPath string) (string, error) {
	parts, err := url.Parse(baseURL)
	if err != nil || (parts.Scheme != "http" && parts.Scheme != "https") || parts.Host == "" {
		return "", NewValueError("Configured OxiCloud base_url must be an absolute http(s) URL.")
	}
	return parts.Scheme + "://" + parts.Host + oxiCloudQuote(davPath, "/"), nil
}

func oxiCloudCheckDestination(target, baseURL, root string) error {
	base, err := url.Parse(baseURL)
	if err != nil {
		return NewValueError("Configured OxiCloud base_url must be an absolute http(s) URL.")
	}
	dest, err := url.Parse(target)
	if err != nil {
		return NewValueError("Destination must use the same origin as the configured OxiCloud base_url.")
	}
	if dest.Scheme != base.Scheme || dest.Host != base.Host {
		return NewValueError("Destination must use the same origin as the configured OxiCloud base_url.")
	}
	if dest.RawQuery != "" || dest.Fragment != "" {
		return NewValueError("Destination must not contain a query string or fragment.")
	}
	if _, err := oxiCloudRequireWithin(oxiCloudUnquote(dest.Path), root, "destination_path"); err != nil {
		return err
	}
	return nil
}

func oxiCloudGuardMoveCopy(source, destination string) error {
	if source == destination {
		return NewValueError("source_path and destination_path are the same resource.")
	}
	if strings.HasPrefix(destination, source+"/") || strings.HasPrefix(source, destination+"/") {
		return NewValueError("source_path and destination_path overlap; a folder cannot be moved or copied into itself or onto its own ancestor.")
	}
	return nil
}

func oxiCloudCollectionIDFromPath(value, root, field string) (string, error) {
	target, err := oxiCloudCollectionTarget(value, root, field)
	if err != nil {
		return "", err
	}
	target = strings.TrimRight(target, "/")
	rel := strings.Trim(strings.TrimPrefix(target, strings.TrimRight(root, "/")), "/")
	if rel == "" {
		return "", NewValueError("%s must name a collection below %s/.", field, root)
	}
	collectionID := rel
	if index := strings.LastIndexByte(rel, '/'); index >= 0 {
		collectionID = rel[index+1:]
	}
	if !oxiCloudCollectionIDRE.MatchString(collectionID) {
		return "", NewValueError("%s contains an unsupported collection id.", field)
	}
	return collectionID, nil
}

// ---------------------------------------------------------------------------
// Field validation
// ---------------------------------------------------------------------------

func oxiCloudETagValue(value string) (string, error) {
	etag := strings.TrimSpace(value)
	if etag == "" {
		return "", nil
	}
	if RuneLen(etag) > oxiCloudMaxEtagChars || oxiCloudHasControlChars(etag) {
		return "", NewValueError("etag contains forbidden characters.")
	}
	for i := 0; i < len(etag); i++ {
		if etag[i] > 0x7e {
			return "", NewValueError("etag contains forbidden characters.")
		}
	}
	return etag, nil
}

func oxiCloudQuotedETag(value any) any {
	etag := strings.TrimSpace(oxiCloudStrOrEmpty(value))
	if etag == "" {
		return nil
	}
	if RuneLen(etag) > oxiCloudMaxEtagChars || oxiCloudHasControlChars(etag) {
		return nil
	}
	for i := 0; i < len(etag); i++ {
		if etag[i] > 0x7e {
			return nil
		}
	}
	if strings.HasPrefix(etag, `"`) {
		return etag
	}
	return `"` + etag + `"`
}

func oxiCloudSingleLine(value, field string, maxChars int, required bool) (string, error) {
	text := strings.TrimSpace(value)
	if required && text == "" {
		return "", NewValueError("%s is required.", field)
	}
	if RuneLen(text) > maxChars {
		return "", NewValueError("%s exceeds %d characters.", field, maxChars)
	}
	if oxiCloudHasControlChars(text) {
		return "", NewValueError("%s contains forbidden control characters.", field)
	}
	return text, nil
}

func oxiCloudMultiline(value, field string, maxChars int) (string, error) {
	if RuneLen(value) > maxChars {
		return "", NewValueError("%s exceeds %d characters.", field, maxChars)
	}
	text := strings.ReplaceAll(value, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	for _, ch := range text {
		if ch == 0 {
			return "", NewValueError("%s contains binary control characters.", field)
		}
		if ch < 0x20 && ch != '\n' && ch != '\t' {
			return "", NewValueError("%s contains binary control characters.", field)
		}
	}
	return text, nil
}

func oxiCloudTextContent(value, field string, maxBytes int) ([]byte, error) {
	text, err := oxiCloudMultiline(value, field, maxBytes)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "" {
		return nil, NewValueError("%s must not be empty.", field)
	}
	data := []byte(text)
	if len(data) > maxBytes {
		return nil, NewValueError("%s exceeds the %d-byte text limit.", field, maxBytes)
	}
	return data, nil
}

func oxiCloudParseISODateTime(text string) (time.Time, bool) {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04:05Z0700",
		"2006-01-02T15:04Z07:00",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04:05Z0700",
		"2006-01-02 15:04Z07:00",
		"2006-01-02 15:04",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

// oxiCloudICSDateTime returns the iCalendar value, property parameters, and
// whether it is a datetime.
func oxiCloudICSDateTime(value, field string) (string, string, error) {
	text, err := oxiCloudSingleLine(value, field, 64, true)
	if err != nil {
		return "", "", err
	}
	if oxiCloudDateOnlyRE.MatchString(text) {
		if _, err := time.Parse("2006-01-02", text); err != nil {
			return "", "", NewValueError("%s must be a valid YYYY-MM-DD date.", field)
		}
		return strings.ReplaceAll(text, "-", ""), ";VALUE=DATE", nil
	}
	parsed, ok := oxiCloudParseISODateTime(strings.ReplaceAll(text, "Z", "+00:00"))
	if !ok {
		return "", "", NewValueError("%s must be an ISO-8601 date or datetime.", field)
	}
	return parsed.UTC().Format("20060102T150405Z"), "", nil
}

func oxiCloudICSEscape(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, ";", `\;`)
	value = strings.ReplaceAll(value, ",", `\,`)
	value = strings.ReplaceAll(value, "\n", `\n`)
	return value
}

func oxiCloudVCardEscape(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, ";", `\;`)
	value = strings.ReplaceAll(value, ",", `\,`)
	value = strings.ReplaceAll(value, "\n", `\n`)
	return value
}

func oxiCloudUnfoldICAL(text string) []string {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := []string{}
	for _, raw := range strings.Split(normalized, "\n") {
		if (strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t")) && len(lines) > 0 {
			lines[len(lines)-1] += raw[1:]
			continue
		}
		lines = append(lines, raw)
	}
	return lines
}

func oxiCloudParseICSEvents(icsText string) []map[string]string {
	events := []map[string]string{}
	var current map[string]string
	for _, line := range oxiCloudUnfoldICAL(icsText) {
		upper := strings.ToUpper(line)
		if upper == "BEGIN:VEVENT" {
			current = map[string]string{}
			continue
		}
		if upper == "END:VEVENT" {
			if current != nil {
				events = append(events, current)
				current = nil
			}
			continue
		}
		if current == nil || !strings.Contains(line, ":") {
			continue
		}
		index := strings.Index(line, ":")
		prop := line[:index]
		value := line[index+1:]
		key := prop
		if semi := strings.Index(prop, ";"); semi >= 0 {
			key = prop[:semi]
		}
		key = strings.ToUpper(key)
		switch key {
		case "SUMMARY", "DTSTART", "DTEND", "LOCATION", "DESCRIPTION", "UID":
			cleaned := strings.ReplaceAll(value, `\n`, "\n")
			cleaned = strings.ReplaceAll(cleaned, `\,`, ",")
			cleaned = strings.ReplaceAll(cleaned, `\;`, ";")
			current[strings.ToLower(key)] = strings.TrimSpace(cleaned)
		}
	}
	return events
}

func oxiCloudParseVCards(vcfText string) []map[string]any {
	cards := []map[string]any{}
	var current map[string]any
	for _, line := range oxiCloudUnfoldICAL(vcfText) {
		upper := strings.ToUpper(line)
		if upper == "BEGIN:VCARD" {
			current = map[string]any{"emails": []string{}, "phones": []string{}}
			continue
		}
		if upper == "END:VCARD" {
			if current != nil {
				cards = append(cards, current)
				current = nil
			}
			continue
		}
		if current == nil || !strings.Contains(line, ":") {
			continue
		}
		index := strings.Index(line, ":")
		prop := line[:index]
		value := strings.TrimSpace(line[index+1:])
		key := prop
		if semi := strings.Index(prop, ";"); semi >= 0 {
			key = prop[:semi]
		}
		key = strings.ToUpper(key)
		switch key {
		case "FN":
			current["name"] = value
		case "ORG":
			current["org"] = strings.TrimSpace(strings.ReplaceAll(value, ";", " "))
		case "EMAIL":
			if value != "" {
				current["emails"] = append(current["emails"].([]string), value)
			}
		case "TEL":
			if value != "" {
				current["phones"] = append(current["phones"].([]string), value)
			}
		case "NOTE":
			if value != "" {
				current["note"] = strings.ReplaceAll(value, `\n`, "\n")
			}
		}
	}
	return cards
}

// ---------------------------------------------------------------------------
// DAV XML parsing
// ---------------------------------------------------------------------------

type oxiCloudResourceType struct {
	Collection  []struct{} `xml:"DAV: collection"`
	Calendar    []struct{} `xml:"urn:ietf:params:xml:ns:caldav calendar"`
	Addressbook []struct{} `xml:"urn:ietf:params:xml:ns:carddav addressbook"`
}

type oxiCloudPropfindProp struct {
	DisplayName   string                `xml:"DAV: displayname"`
	ResourceType  *oxiCloudResourceType `xml:"DAV: resourcetype"`
	ContentLength string                `xml:"DAV: getcontentlength"`
	LastModified  string                `xml:"DAV: getlastmodified"`
	ContentType   string                `xml:"DAV: getcontenttype"`
	ETag          string                `xml:"DAV: getetag"`
}

type oxiCloudPropstat struct {
	Prop oxiCloudPropfindProp `xml:"DAV: prop"`
}

type oxiCloudPropfindResponse struct {
	Href      string             `xml:"DAV: href"`
	Propstats []oxiCloudPropstat `xml:"DAV: propstat"`
}

type oxiCloudPropfindDoc struct {
	Responses []oxiCloudPropfindResponse `xml:"DAV: response"`
}

type oxiCloudDAVEntry struct {
	Name          string
	Href          string
	RawHref       string
	IsDir         bool
	IsCalendar    bool
	IsAddressbook bool
	Size          *int64
	ContentType   string
	Modified      string
	ETag          string
}

func (e oxiCloudDAVEntry) output() map[string]any {
	out := map[string]any{
		"name":         e.Name,
		"href":         e.Href,
		"is_dir":       e.IsDir,
		"size":         nil,
		"content_type": nil,
		"modified":     nil,
	}
	if e.Size != nil {
		out["size"] = *e.Size
	}
	if e.ContentType != "" {
		out["content_type"] = e.ContentType
	}
	if e.Modified != "" {
		out["modified"] = e.Modified
	}
	return out
}

func oxiCloudParsePropfindEntries(xmlText string) ([]oxiCloudDAVEntry, error) {
	var doc oxiCloudPropfindDoc
	if err := xml.Unmarshal([]byte(xmlText), &doc); err != nil {
		return nil, err
	}
	entries := make([]oxiCloudDAVEntry, 0, len(doc.Responses))
	for _, response := range doc.Responses {
		if len(response.Propstats) == 0 {
			continue
		}
		prop := response.Propstats[0].Prop
		entry := oxiCloudDAVEntry{
			RawHref:     response.Href,
			Href:        oxiCloudUnquote(response.Href),
			ContentType: strings.TrimSpace(prop.ContentType),
			Modified:    strings.TrimSpace(prop.LastModified),
			ETag:        strings.TrimSpace(prop.ETag),
		}
		if prop.ResourceType != nil {
			entry.IsDir = len(prop.ResourceType.Collection) > 0
			entry.IsCalendar = len(prop.ResourceType.Calendar) > 0
			entry.IsAddressbook = len(prop.ResourceType.Addressbook) > 0
		}
		display := strings.TrimSpace(prop.DisplayName)
		href := strings.TrimRight(response.Href, "/")
		leaf := href
		if index := strings.LastIndexByte(href, '/'); index >= 0 {
			leaf = href[index+1:]
		}
		entry.Name = display
		if entry.Name == "" {
			entry.Name = oxiCloudUnquote(leaf)
		}
		sizeText := strings.TrimSpace(prop.ContentLength)
		if sizeText != "" {
			allDigits := true
			for i := 0; i < len(sizeText); i++ {
				if sizeText[i] < '0' || sizeText[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				if parsed, err := strconv.ParseInt(sizeText, 10, 64); err == nil {
					entry.Size = &parsed
				}
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

type oxiCloudReportProp struct {
	ETag         string `xml:"DAV: getetag"`
	CalendarData string `xml:"urn:ietf:params:xml:ns:caldav calendar-data"`
	AddressData  string `xml:"urn:ietf:params:xml:ns:carddav address-data"`
}

type oxiCloudReportPropstat struct {
	Prop oxiCloudReportProp `xml:"DAV: prop"`
}

type oxiCloudReportResponse struct {
	Href      string                   `xml:"DAV: href"`
	Propstats []oxiCloudReportPropstat `xml:"DAV: propstat"`
}

type oxiCloudReportDoc struct {
	Responses []oxiCloudReportResponse `xml:"DAV: response"`
}

func oxiCloudParseReportResponses(xmlText string) ([]oxiCloudReportResponse, error) {
	var doc oxiCloudReportDoc
	if err := xml.Unmarshal([]byte(xmlText), &doc); err != nil {
		return nil, err
	}
	return doc.Responses, nil
}

func oxiCloudMultistatusStatuses(data []byte) ([]string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	statuses := []string{}
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "status" || start.Name.Space != "DAV:" {
			continue
		}
		var text string
		if err := decoder.DecodeElement(&text, &start); err != nil {
			return nil, err
		}
		statuses = append(statuses, text)
	}
	return statuses, nil
}

// ---------------------------------------------------------------------------
// Response checks
// ---------------------------------------------------------------------------

func oxiCloudCheckMultistatus(resp *HTTPResponse, action string) error {
	if strings.TrimSpace(string(resp.Body)) == "" {
		return NewValueError("Refused: %s returned an empty multistatus response.", action)
	}
	statuses, err := oxiCloudMultistatusStatuses(resp.Body)
	if err != nil {
		return NewValueError("Refused: %s returned an unreadable multistatus response.", action)
	}
	failures := map[string]bool{}
	for _, status := range statuses {
		fields := strings.Fields(status)
		if len(fields) > 1 && !strings.HasPrefix(fields[1], "2") {
			failures[fields[1]] = true
		}
	}
	if len(failures) == 0 {
		return nil
	}
	codes := make([]string, 0, len(failures))
	for code := range failures {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	return NewValueError("Refused: %s was not applied; the server reported HTTP %s.", action, strings.Join(codes, ", "))
}

func oxiCloudCheckWriteResponse(resp *HTTPResponse, action string, allowed ...int) error {
	if oxiCloudRedirectStatuses[resp.StatusCode] {
		return NewValueError("Refused: upstream redirected with HTTP %d; writes never follow redirects.", resp.StatusCode)
	}
	if resp.StatusCode == 412 {
		return NewValueError("Refused: %s precondition failed (HTTP 412); the resource changed or already exists.", action)
	}
	if resp.StatusCode == 409 {
		return NewValueError("Refused: %s conflicted with the current server state (HTTP 409).", action)
	}
	for _, code := range allowed {
		if resp.StatusCode == code {
			return nil
		}
	}
	if resp.StatusCode >= 400 {
		return &HTTPStatusError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	return NewValueError("Unexpected HTTP %d while trying to %s.", resp.StatusCode, action)
}

func oxiCloudCheckCreateResponse(resp *HTTPResponse, action string) error {
	if resp.StatusCode == 405 {
		return NewValueError("Refused: %s was rejected with HTTP 405; the collection already exists or the server does not allow that method here.", action)
	}
	return oxiCloudCheckWriteResponse(resp, action, 200, 201, 204)
}

// ---------------------------------------------------------------------------
// Content-Range and UTF-8 window decoding
// ---------------------------------------------------------------------------

func oxiCloudParseContentRange(value string) (*int64, *int64, *int64) {
	match := oxiCloudContentRangeRE.FindStringSubmatch(strings.TrimSpace(value))
	if match == nil {
		return nil, nil, nil
	}
	var start, end, total *int64
	if match[1] != "" {
		if parsed, err := strconv.ParseInt(match[1], 10, 64); err == nil {
			start = &parsed
		}
		if parsed, err := strconv.ParseInt(match[2], 10, 64); err == nil {
			end = &parsed
		}
	}
	if match[3] != "*" {
		if parsed, err := strconv.ParseInt(match[3], 10, 64); err == nil {
			total = &parsed
		}
	}
	return start, end, total
}

func oxiCloudDecodeCompleteUTF8(data []byte) (string, int, error) {
	if utf8.Valid(data) {
		return string(data), len(data), nil
	}
	firstInvalid := 0
	for firstInvalid < len(data) {
		_, size := utf8.DecodeRune(data[firstInvalid:])
		if size == 1 && data[firstInvalid] >= 0x80 {
			break
		}
		firstInvalid += size
	}
	remaining := len(data) - firstInvalid
	truncatedTail := remaining > 0 && remaining <= 3 && oxiCloudTruncatedUTF8Tail(data[firstInvalid:])
	if !truncatedTail {
		return "", 0, NewValueError("upstream body is not valid UTF-8 text")
	}
	prefix := data[:firstInvalid]
	if !utf8.Valid(prefix) {
		return "", 0, NewValueError("upstream body is not valid UTF-8 text")
	}
	return string(prefix), firstInvalid, nil
}

func oxiCloudTruncatedUTF8Tail(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	need := 0
	switch {
	case data[0] >= 0xc2 && data[0] <= 0xdf:
		need = 2
	case data[0] >= 0xe0 && data[0] <= 0xef:
		need = 3
	case data[0] >= 0xf0 && data[0] <= 0xf4:
		need = 4
	default:
		return false
	}
	if len(data) >= need {
		return false
	}
	for _, ch := range data[1:] {
		if ch < 0x80 || ch > 0xbf {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Adapter and HTTP plumbing
// ---------------------------------------------------------------------------

type oxiCloudRangeNotSatisfiable struct {
	total *int64
}

func (e *oxiCloudRangeNotSatisfiable) Error() string {
	return "requested byte range is not satisfiable"
}

type oxiCloudByteWindow struct {
	data           []byte
	dataStart      int64
	total          *int64
	rangeSupported bool
	contentType    string
	etag           string
}

type oxiCloudAdapter struct {
	cfg         *config.AppConfig
	creds       store.CredentialStore
	client      *http.Client
	baseURL     string
	webdavRoot  string
	caldavRoot  string
	carddavRoot string
	maxBytes    int
	maxChars    int
}

func (o *oxiCloudAdapter) auth(ctx context.Context) (string, string, error) {
	creds, err := ResolveUserCreds(ctx, o.cfg, o.creds, "oxicloud")
	if err != nil {
		return "", "", err
	}
	username := CredValue(creds, "username")
	password := CredValue(creds, "app_password")
	if username == "" || password == "" {
		email, _ := RequireUserEmail(ctx, o.cfg)
		return "", "", &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("OxiCloud credentials incomplete for user %s.", email)}
	}
	return username, password, nil
}

// request performs one DAV/REST call with Basic auth. followRedirects mirrors
// the follow_redirects flag of the Python per-call client.
func (o *oxiCloudAdapter) request(ctx context.Context, username, password, method, target string, query url.Values, headers http.Header, body []byte, followRedirects bool) (*HTTPResponse, error) {
	full := target
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		full = o.baseURL + oxiCloudEncodeTarget(target)
	}
	if len(query) > 0 {
		parsed, err := url.Parse(full)
		if err != nil {
			return nil, err
		}
		values := parsed.Query()
		for key, items := range query {
			for _, item := range items {
				values.Add(key, item)
			}
		}
		parsed.RawQuery = values.Encode()
		full = parsed.String()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, full, reader)
	if err != nil {
		return nil, err
	}
	request.SetBasicAuth(username, password)
	for key, values := range headers {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	client, err := clientFor(o.cfg, o.client, ClientOptions{NoRedirect: !followRedirects})
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			return nil, &TimeoutError{Err: err}
		}
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	return &HTTPResponse{StatusCode: response.StatusCode, Header: response.Header.Clone(), Body: data, URL: full}, nil
}

// byteWindow reads a bounded byte window with HTTP Range, falling back to a
// bounded full read, mirroring _read_byte_window.
func (o *oxiCloudAdapter) byteWindow(ctx context.Context, username, password, target string, offset, wantBytes, maxFullBytes, probeBack int) (*oxiCloudByteWindow, error) {
	if probeBack < 0 {
		probeBack = 0
	}
	start := offset - probeBack
	if start < 0 {
		start = 0
	}
	endExclusive := offset + wantBytes + probeBack + 8
	headers := http.Header{
		"Range":           {fmt.Sprintf("bytes=%d-%d", start, endExclusive-1)},
		"Accept-Encoding": {"identity"},
	}
	full := o.baseURL + oxiCloudEncodeTarget(target)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	if err != nil {
		return nil, err
	}
	request.SetBasicAuth(username, password)
	for key, values := range headers {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	client, err := clientFor(o.cfg, o.client, ClientOptions{NoRedirect: true})
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			return nil, &TimeoutError{Err: err}
		}
		return nil, err
	}
	defer response.Body.Close()

	window := &oxiCloudByteWindow{}
	switch {
	case oxiCloudRedirectStatuses[response.StatusCode]:
		_, _ = io.Copy(io.Discard, response.Body)
		return nil, NewValueError("Refused: upstream redirected with HTTP %d; DAV redirects are not followed.", response.StatusCode)
	case response.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		_, _ = io.Copy(io.Discard, response.Body)
		_, _, total := oxiCloudParseContentRange(response.Header.Get("Content-Range"))
		if total == nil {
			if contentLength := strings.TrimSpace(response.Header.Get("Content-Length")); contentLength != "" && oxiCloudEpochSecondsRE.MatchString(contentLength) {
				if parsed, err := strconv.ParseInt(contentLength, 10, 64); err == nil {
					total = &parsed
				}
			}
		}
		return nil, &oxiCloudRangeNotSatisfiable{total: total}
	case response.StatusCode == http.StatusPartialContent:
		crStart, _, crTotal := oxiCloudParseContentRange(response.Header.Get("Content-Range"))
		if crTotal == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			return nil, NewValueError("Refused: upstream returned a partial response without a total size.")
		}
		window.total = crTotal
		if crStart != nil {
			window.dataStart = *crStart
		} else {
			window.dataStart = int64(start)
		}
		window.rangeSupported = true
	default:
		if response.StatusCode >= 400 {
			_, _ = io.Copy(io.Discard, response.Body)
			return nil, &HTTPStatusError{StatusCode: response.StatusCode, URL: full}
		}
		if contentLength := strings.TrimSpace(response.Header.Get("Content-Length")); contentLength != "" && oxiCloudEpochSecondsRE.MatchString(contentLength) {
			if parsed, err := strconv.ParseInt(contentLength, 10, 64); err == nil {
				window.total = &parsed
			}
		}
		if window.total != nil && *window.total > int64(maxFullBytes) {
			_, _ = io.Copy(io.Discard, response.Body)
			return nil, NewValueError("Refused: file size %d bytes exceeds limit %d bytes; the backend ignored the Range request, so pagination is unavailable.", *window.total, maxFullBytes)
		}
		fallbackCap := maxFullBytes + 1
		if window.total != nil && int(*window.total) < fallbackCap {
			fallbackCap = int(*window.total)
		}
		if offset > fallbackCap {
			_, _ = io.Copy(io.Discard, response.Body)
			return nil, &oxiCloudRangeNotSatisfiable{total: window.total}
		}
	}

	capLen := 0
	if window.rangeSupported {
		capLen = wantBytes + probeBack + 16
	} else if window.total != nil {
		capLen = int(*window.total)
		if capLen > maxFullBytes {
			capLen = maxFullBytes
		}
	} else {
		capLen = maxFullBytes + 1
	}

	buffer := make([]byte, 0, oxiCloudMinInt(capLen, 1<<20))
	for len(buffer) < capLen {
		remaining := capLen - len(buffer)
		chunk := make([]byte, oxiCloudMinInt(remaining, 32*1024))
		read, readErr := response.Body.Read(chunk)
		if read > 0 {
			buffer = append(buffer, chunk[:read]...)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
		if read == 0 {
			break
		}
	}
	if window.total == nil && !window.rangeSupported && len(buffer) > maxFullBytes {
		return nil, NewValueError("Refused: file size exceeds limit %d bytes; the backend ignored the Range request, so pagination is unavailable.", maxFullBytes)
	}
	window.data = buffer
	window.contentType = response.Header.Get("Content-Type")
	window.etag, err = oxiCloudETagValue(response.Header.Get("ETag"))
	if err != nil {
		return nil, err
	}
	return window, nil
}

func (o *oxiCloudAdapter) fetchDAVText(ctx context.Context, username, password, target string, maxBytes int, expectedSuffix string) (string, string, error) {
	resp, err := o.request(ctx, username, password, http.MethodGet, target, nil, nil, nil, false)
	if err != nil {
		return "", "", err
	}
	if oxiCloudRedirectStatuses[resp.StatusCode] {
		return "", "", NewValueError("Refused: upstream redirected with HTTP %d; DAV redirects are not followed.", resp.StatusCode)
	}
	if err := resp.EnsureSuccess(); err != nil {
		return "", "", err
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType != "" && !limits.IsAllowedTextFile(target, contentType) {
		return "", "", NewValueError("Refused: content-type '%s' is not text.", contentType)
	}
	if contentLength := strings.TrimSpace(resp.Header.Get("Content-Length")); contentLength != "" && oxiCloudEpochSecondsRE.MatchString(contentLength) {
		if parsed, err := strconv.Atoi(contentLength); err == nil && parsed > maxBytes {
			return "", "", NewValueError("Refused: resource size %d bytes exceeds limit %d bytes.", parsed, maxBytes)
		}
	}
	if len(resp.Body) > maxBytes {
		return "", "", NewValueError("Refused: resource size exceeds limit %d bytes.", maxBytes)
	}
	etag, err := oxiCloudETagValue(resp.Header.Get("ETag"))
	if err != nil {
		return "", "", err
	}
	text := strings.ToValidUTF8(string(resp.Body), "\uFFFD")
	if strings.TrimSpace(text) == "" {
		return "", "", NewValueError("Refused: upstream resource is empty.")
	}
	if strings.HasSuffix(expectedSuffix, ".ics") && !strings.Contains(strings.ToUpper(text), "BEGIN:VCALENDAR") {
		return "", "", NewValueError("Refused: resource is not an iCalendar document.")
	}
	if strings.HasSuffix(expectedSuffix, ".vcf") && !strings.Contains(strings.ToUpper(text), "BEGIN:VCARD") {
		return "", "", NewValueError("Refused: resource is not a vCard document.")
	}
	return text, etag, nil
}

// ---------------------------------------------------------------------------
// Discovery
// ---------------------------------------------------------------------------

type oxiCloudCollection struct {
	Path string
	Name string
}

func (o *oxiCloudAdapter) discoveryRoots(username, davRoot string) []string {
	return []string{davRoot + "/" + oxiCloudQuote(username, "") + "/", davRoot + "/"}
}

func (o *oxiCloudAdapter) discoverEntries(ctx context.Context, username, password string, roots []string, kind string, followRedirects bool) ([]oxiCloudDAVEntry, error) {
	headers := http.Header{"Depth": {"1"}, "Content-Type": {"application/xml; charset=utf-8"}}
	for _, root := range roots {
		resp, err := o.request(ctx, username, password, "PROPFIND", root, nil, headers, []byte(oxiCloudDiscoveryPropfindBody), followRedirects)
		if err != nil {
			continue
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
			continue
		}
		if err := resp.EnsureSuccess(); err != nil {
			continue
		}
		entries, err := oxiCloudParsePropfindEntries(string(resp.Body))
		if err != nil {
			return nil, err
		}
		typed := make([]oxiCloudDAVEntry, 0, len(entries))
		for _, entry := range entries {
			flagged := entry.IsCalendar
			if kind != "calendar" {
				flagged = entry.IsAddressbook
			}
			if flagged && entry.RawHref != "" {
				typed = append(typed, entry)
			}
		}
		if len(typed) > 0 {
			return typed, nil
		}
		rootNorm := strings.TrimRight(oxiCloudUnquote(root), "/")
		children := make([]oxiCloudDAVEntry, 0, len(entries))
		for _, entry := range entries {
			if entry.IsDir && entry.RawHref != "" && strings.TrimRight(entry.Href, "/") != rootNorm {
				children = append(children, entry)
			}
		}
		if len(children) > 0 {
			return children, nil
		}
		return []oxiCloudDAVEntry{{RawHref: root, Href: oxiCloudUnquote(root)}}, nil
	}
	if len(roots) == 0 {
		return nil, nil
	}
	return []oxiCloudDAVEntry{{RawHref: roots[0], Href: oxiCloudUnquote(roots[0])}}, nil
}

func (o *oxiCloudAdapter) discoverCollections(ctx context.Context, username, password string, roots []string, kind string, followRedirects bool) ([]string, error) {
	entries, err := o.discoverEntries(ctx, username, password, roots, kind, followRedirects)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, entry := range entries {
		if entry.RawHref != "" {
			out = append(out, entry.RawHref)
		}
	}
	return out, nil
}

func (o *oxiCloudAdapter) listedCollections(ctx context.Context, username, password string, roots []string, kind, davRoot, field string, followRedirects bool) ([]oxiCloudCollection, error) {
	entries, err := o.discoverEntries(ctx, username, password, roots, kind, followRedirects)
	if err != nil {
		return nil, err
	}
	collections := []oxiCloudCollection{}
	seen := map[string]bool{}
	for _, entry := range entries {
		raw := oxiCloudServerHrefPath(entry.RawHref)
		if raw == "" {
			continue
		}
		target, err := oxiCloudCollectionTarget(raw, davRoot, field)
		if err != nil {
			continue
		}
		if seen[target] {
			continue
		}
		seen[target] = true
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			trimmed := strings.TrimRight(target, "/")
			if index := strings.LastIndexByte(trimmed, '/'); index >= 0 {
				name = trimmed[index+1:]
			} else {
				name = trimmed
			}
		}
		collections = append(collections, oxiCloudCollection{Path: target, Name: name})
	}
	if len(collections) > 50 {
		collections = collections[:50]
	}
	return collections, nil
}

// restList mirrors _rest_list for the CardDAV-adjacent REST endpoints.
func (o *oxiCloudAdapter) restList(ctx context.Context, username, password, target, action string, params url.Values) ([]map[string]any, error) {
	resp, err := o.request(ctx, username, password, http.MethodGet, target, params, nil, nil, true)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, NewValueError("%s: the address book was not found", action)
	}
	if err := resp.EnsureSuccess(); err != nil {
		return nil, err
	}
	payload, err := resp.JSON()
	if err != nil {
		return nil, err
	}
	array, ok := ArrayValue(payload)
	if !ok {
		return nil, NewValueError("%s: upstream returned an unexpected response shape", action)
	}
	rows := make([]map[string]any, 0, len(array))
	for _, item := range array {
		if object, ok := ObjectValue(item); ok {
			rows = append(rows, object)
		}
	}
	return rows, nil
}

// ---------------------------------------------------------------------------
// Contact/event shaping
// ---------------------------------------------------------------------------

func oxiCloudContactResourcePath(root, bookID, uid string) any {
	if uid == "" || RuneLen(uid) > 256 || strings.ContainsAny(uid, "/\\\x00\r\n") {
		return nil
	}
	return root + "/" + oxiCloudQuote(bookID, "") + "/" + oxiCloudQuote(uid, "") + ".vcf"
}

func oxiCloudContactSummary(contact map[string]any, root, bookID, bookPath string) map[string]any {
	uid := strings.TrimSpace(oxiCloudStrOrEmpty(contact["uid"]))
	notes := oxiCloudStrOrEmpty(contact["notes"])
	var uidValue any
	if uid != "" {
		uidValue = uid
	}
	var notesValue any
	if notes != "" {
		truncated := notes
		if RuneLen(notes) > 500 {
			runes := []rune(notes)
			truncated = string(runes[:500]) + "…"
		}
		notesValue = truncated
	}
	addresses := []any{}
	if array, ok := ArrayValue(contact["address"]); ok {
		for _, item := range array {
			object, ok := ObjectValue(item)
			if !ok {
				continue
			}
			addresses = append(addresses, map[string]any{
				"street":      object["street"],
				"city":        object["city"],
				"state":       object["state"],
				"postal_code": object["postal_code"],
				"country":     object["country"],
				"type":        object["type"],
			})
		}
	}
	return map[string]any{
		"id":               contact["id"],
		"uid":              uidValue,
		"resource_path":    oxiCloudContactResourcePath(root, bookID, uid),
		"etag":             oxiCloudQuotedETag(contact["etag"]),
		"addressbook_id":   bookID,
		"addressbook_path": bookPath,
		"name":             contact["full_name"],
		"first_name":       contact["first_name"],
		"last_name":        contact["last_name"],
		"nickname":         contact["nickname"],
		"org":              contact["organization"],
		"title":            contact["title"],
		"emails":           oxiCloudStringList(contact["email"], "email"),
		"phones":           oxiCloudStringList(contact["phone"], "number"),
		"addresses":        addresses,
		"birthday":         contact["birthday"],
		"anniversary":      contact["anniversary"],
		"notes":            notesValue,
	}
}

func oxiCloudGroupSummary(group map[string]any, bookPath string) map[string]any {
	return map[string]any{
		"id":               group["id"],
		"name":             group["name"],
		"address_book_id":  group["address_book_id"],
		"addressbook_path": bookPath,
		"members_count":    group["members_count"],
	}
}

func oxiCloudContactHaystack(contact map[string]any) string {
	emails := strings.Join(oxiCloudStringList(contact["email"], "email"), " ")
	phones := strings.Join(oxiCloudStringList(contact["phone"], "number"), " ")
	parts := []string{
		oxiCloudStrOrEmpty(contact["full_name"]),
		oxiCloudStrOrEmpty(contact["nickname"]),
		oxiCloudStrOrEmpty(contact["organization"]),
		oxiCloudStrOrEmpty(contact["title"]),
		emails,
		phones,
	}
	return strings.ToLower(strings.Join(parts, " "))
}

func oxiCloudEventInRange(event map[string]string, startYMD, endYMD string) bool {
	dt := strings.ReplaceAll(event["dtstart"], "-", "")
	match := oxiCloudEventRangeRE.FindStringSubmatch(dt)
	if match == nil {
		return true
	}
	ymd := match[1] + "-" + match[2] + "-" + match[3]
	return startYMD <= ymd && ymd <= endYMD
}

// ---------------------------------------------------------------------------
// ICS/VCF construction and in-place updates
// ---------------------------------------------------------------------------

func oxiCloudMkCalendarXML(displayName string) []byte {
	return []byte(`<?xml version="1.0" encoding="utf-8" ?>
<c:mkcalendar xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:set><d:prop><d:displayname>` + oxiCloudXMLText(displayName) + `</d:displayname></d:prop></d:set>
</c:mkcalendar>`)
}

func oxiCloudMkAddressbookXML(displayName string) []byte {
	return []byte(`<?xml version="1.0" encoding="utf-8" ?>
<d:mkcol xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:set><d:prop>
    <d:resourcetype><d:collection/><card:addressbook/></d:resourcetype>
    <d:displayname>` + oxiCloudXMLText(displayName) + `</d:displayname>
  </d:prop></d:set>
</d:mkcol>`)
}

func oxiCloudPropPatchDisplayNameXML(displayName string) []byte {
	return []byte(`<?xml version="1.0" encoding="utf-8" ?>
<d:propertyupdate xmlns:d="DAV:">
  <d:set><d:prop><d:displayname>` + oxiCloudXMLText(displayName) + `</d:displayname></d:prop></d:set>
</d:propertyupdate>`)
}

func oxiCloudXMLText(value string) string {
	value = strings.ReplaceAll(value, "&", "&amp;")
	value = strings.ReplaceAll(value, "<", "&lt;")
	return strings.ReplaceAll(value, ">", "&gt;")
}

func oxiCloudBuildICS(summary, start, end, description, location, uid string) (string, error) {
	dtstart, dtstartParams, err := oxiCloudICSDateTime(start, "start")
	if err != nil {
		return "", err
	}
	lines := []string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//ilnmors-mcp//OxiCloud CalDAV//EN",
		"BEGIN:VEVENT",
		"UID:" + oxiCloudICSEscape(uid),
		"DTSTAMP:" + time.Now().UTC().Format("20060102T150405Z"),
		"DTSTART" + dtstartParams + ":" + dtstart,
		"SUMMARY:" + oxiCloudICSEscape(summary),
	}
	if end != "" {
		dtend, dtendParams, err := oxiCloudICSDateTime(end, "end")
		if err != nil {
			return "", err
		}
		lines = append(lines, "DTEND"+dtendParams+":"+dtend)
	}
	if description != "" {
		lines = append(lines, "DESCRIPTION:"+oxiCloudICSEscape(description))
	}
	if location != "" {
		lines = append(lines, "LOCATION:"+oxiCloudICSEscape(location))
	}
	lines = append(lines, "END:VEVENT", "END:VCALENDAR")
	return strings.Join(lines, "\r\n") + "\r\n", nil
}

type oxiCloudEventReplacements struct {
	order  []string
	values map[string]string
}

func (r *oxiCloudEventReplacements) set(key, line string) {
	if r.values == nil {
		r.values = map[string]string{}
	}
	if _, exists := r.values[key]; !exists {
		r.order = append(r.order, key)
	}
	r.values[key] = line
}

func oxiCloudReplaceEventProps(icsText string, replacements *oxiCloudEventReplacements) (string, error) {
	lines := oxiCloudUnfoldICAL(icsText)
	hasEvent := false
	for _, line := range lines {
		if strings.ToUpper(line) == "BEGIN:VEVENT" {
			hasEvent = true
			break
		}
	}
	if !hasEvent {
		return "", NewValueError("Refused: existing resource has no VEVENT component.")
	}
	out := []string{}
	inFirstEvent := false
	firstDone := false
	seen := map[string]bool{}
	for _, line := range lines {
		upper := strings.ToUpper(line)
		if upper == "BEGIN:VEVENT" && !firstDone {
			inFirstEvent = true
			out = append(out, line)
			continue
		}
		if upper == "END:VEVENT" && inFirstEvent {
			for _, key := range replacements.order {
				if !seen[key] {
					out = append(out, replacements.values[key])
				}
			}
			inFirstEvent = false
			firstDone = true
			out = append(out, line)
			continue
		}
		if inFirstEvent && strings.Contains(line, ":") {
			index := strings.Index(line, ":")
			prop := line[:index]
			key := prop
			if semi := strings.Index(prop, ";"); semi >= 0 {
				key = prop[:semi]
			}
			key = strings.ToUpper(key)
			if _, managed := replacements.values[key]; managed {
				if seen[key] {
					continue
				}
				out = append(out, replacements.values[key])
				seen[key] = true
				continue
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "\r\n") + "\r\n", nil
}

type oxiCloudCardReplacements struct {
	order  []string
	values map[string][]string
}

func (r *oxiCloudCardReplacements) set(key string, values []string) {
	if r.values == nil {
		r.values = map[string][]string{}
	}
	if _, exists := r.values[key]; !exists {
		r.order = append(r.order, key)
	}
	r.values[key] = values
}

func oxiCloudReplaceVCardProps(vcfText string, replacements *oxiCloudCardReplacements) (string, error) {
	lines := oxiCloudUnfoldICAL(vcfText)
	hasCard := false
	for _, line := range lines {
		if strings.ToUpper(line) == "BEGIN:VCARD" {
			hasCard = true
			break
		}
	}
	if !hasCard {
		return "", NewValueError("Refused: existing resource has no VCARD component.")
	}
	managed := map[string]bool{}
	for key := range replacements.values {
		managed[strings.ToUpper(key)] = true
	}
	out := []string{}
	inFirstCard := false
	firstDone := false
	inserted := false
	insertAll := func() {
		for _, key := range replacements.order {
			for _, value := range replacements.values[key] {
				out = append(out, key+":"+value)
			}
		}
	}
	for _, line := range lines {
		upper := strings.ToUpper(line)
		if upper == "BEGIN:VCARD" && !firstDone {
			inFirstCard = true
			out = append(out, line)
			continue
		}
		if upper == "END:VCARD" && inFirstCard {
			if !inserted {
				insertAll()
			}
			inFirstCard = false
			firstDone = true
			out = append(out, line)
			continue
		}
		if inFirstCard && strings.Contains(line, ":") {
			index := strings.Index(line, ":")
			prop := line[:index]
			key := prop
			if semi := strings.Index(prop, ";"); semi >= 0 {
				key = prop[:semi]
			}
			if managed[strings.ToUpper(key)] {
				if !inserted {
					insertAll()
					inserted = true
				}
				continue
			}
		}
		out = append(out, line)
	}
	result := strings.Join(out, "\r\n") + "\r\n"
	if !oxiCloudFNPropertyRE.MatchString(result) {
		return "", NewValueError("Refused: vCard update would remove the required FN property.")
	}
	return result, nil
}

// ---------------------------------------------------------------------------
// Tool arguments and schemas
// ---------------------------------------------------------------------------

type oxiCloudArgSpec struct {
	name     string
	typ      string // "string", "string|null", "integer", "boolean"
	desc     string
	def      any
	required bool
}

type oxiCloudArgs struct {
	values map[string]any
}

func (a *oxiCloudArgs) str(name string) string {
	if value, ok := a.values[name]; ok {
		if text, ok := ValueString(value); ok {
			return text
		}
	}
	return ""
}

func (a *oxiCloudArgs) has(name string) bool {
	value, ok := a.values[name]
	return ok && value != nil
}

func (a *oxiCloudArgs) intv(name string, def int) int {
	if value, ok := a.values[name]; ok {
		if number, ok := IntValue(value); ok {
			return number
		}
	}
	return def
}

func (a *oxiCloudArgs) boolv(name string, def bool) bool {
	if value, ok := a.values[name]; ok {
		if flag, ok := BoolValue(value); ok {
			return flag
		}
	}
	return def
}

func (a *oxiCloudArgs) raw(name string) any {
	return a.values[name]
}

func oxiCloudBindArgs(specs []oxiCloudArgSpec, args map[string]any) (*oxiCloudArgs, error) {
	out := &oxiCloudArgs{values: map[string]any{}}
	for _, spec := range specs {
		value, present := ArgPresent(args, spec.name)
		if present {
			switch spec.typ {
			case "integer":
				if _, isBool := value.(bool); isBool {
					return nil, NewValueError("%s must be an integer.", spec.name)
				}
				if _, ok := IntValue(value); !ok {
					return nil, NewValueError("%s must be an integer.", spec.name)
				}
			case "boolean":
				if _, ok := BoolValue(value); !ok {
					return nil, NewValueError("%s must be a boolean.", spec.name)
				}
			default:
				if _, ok := ValueString(value); !ok {
					return nil, NewValueError("%s must be a string.", spec.name)
				}
			}
			out.values[spec.name] = value
			continue
		}
		if spec.def != nil {
			out.values[spec.name] = spec.def
		}
	}
	return out, nil
}

func oxiCloudToolSchema(args []oxiCloudArgSpec) json.RawMessage {
	required := []string{}
	properties := map[string]any{}
	for _, arg := range args {
		if arg.required {
			required = append(required, arg.name)
		}
		switch arg.typ {
		case "integer":
			if arg.def != nil {
				properties[arg.name] = PropIntDefault(arg.desc, arg.def.(int))
			} else {
				properties[arg.name] = PropInt(arg.desc)
			}
		case "boolean":
			if arg.def != nil {
				properties[arg.name] = PropBoolDefault(arg.desc, arg.def.(bool))
			} else {
				properties[arg.name] = map[string]any{"type": "boolean", "description": arg.desc}
			}
		case "string|null":
			properties[arg.name] = PropStringNull(arg.desc)
		default:
			if arg.def != nil {
				properties[arg.name] = PropStringDefault(arg.desc, arg.def.(string))
			} else {
				properties[arg.name] = PropString(arg.desc)
			}
		}
	}
	return SchemaObject(required, properties)
}

type oxiCloudToolSpec struct {
	name        string
	description string
	prefix      string
	readOnly    bool
	destructive bool
	idempotent  bool
	args        []oxiCloudArgSpec
}

func oxiCloudArg(name, typ, desc string, def any, required bool) oxiCloudArgSpec {
	return oxiCloudArgSpec{name: name, typ: typ, desc: desc, def: def, required: required}
}

var _ ServiceRegistrar = RegisterOxiCloud

var oxiCloudToolSpecs = []oxiCloudToolSpec{
	{
		name: "oxicloud_events_list", description: "List OxiCloud CalDAV events for the logged-in user between YYYY-MM-DD dates (default: today + 7 days).",
		prefix: "Error querying OxiCloud calendar", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("start_date", "string", "First day to include (YYYY-MM-DD).", "", false),
			oxiCloudArg("end_date", "string", "Last day to include (YYYY-MM-DD).", "", false),
			oxiCloudArg("calendar_path", "string", "Optional calendar collection path.", "", false),
		},
	},
	{
		name: "oxicloud_contacts_search", description: "Search OxiCloud CardDAV contacts for the logged-in user by name, email, phone, or org.",
		prefix: "Error querying OxiCloud contacts", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("query", "string", "Case-insensitive search text.", nil, true),
			oxiCloudArg("addressbook_path", "string", "Optional address book collection path.", "", false),
		},
	},
	{
		name: "oxicloud_files_list", description: "List files and folders in the logged-in user's OxiCloud WebDAV drive (read-only).",
		prefix: "Error listing OxiCloud WebDAV", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{oxiCloudArg("path", "string", "Relative folder path (empty for the drive root).", "", false)},
	},
	{
		name: "oxicloud_file_text_read", description: "Read one bounded UTF-8 text page; continue from `next_offset` (bytes) until `has_more` is false.",
		prefix: "Error reading OxiCloud file", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("path", "string", "Relative WebDAV file path.", nil, true),
			oxiCloudArg("limit_chars", "integer", "Maximum characters to return (at least 256).", 6000, false),
			oxiCloudArg("offset", "integer", "Byte offset to start at (use next_offset).", 0, false),
		},
	},
	{
		name: "oxicloud_file_bytes_read", description: "Download one bounded binary chunk (base64) from the WebDAV drive; continue from `next_offset`.",
		prefix: "Error reading OxiCloud file bytes", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("path", "string", "Relative WebDAV file path.", nil, true),
			oxiCloudArg("offset", "integer", "Byte offset to start at (use next_offset).", 0, false),
			oxiCloudArg("length", "integer", "Requested chunk length in bytes (max 4096).", oxiCloudDefaultBinaryChunk, false),
		},
	},
	{
		name: "oxicloud_files_search", description: "Search file and folder names under an explicit, bounded WebDAV scope (Depth: 1 walk).",
		prefix: "Error searching OxiCloud files", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("query", "string", "Case-insensitive name fragment.", nil, true),
			oxiCloudArg("path", "string", "Relative folder to search under (empty for the drive root).", "", false),
			oxiCloudArg("max_depth", "integer", "Maximum folder depth to walk (1..8).", 3, false),
			oxiCloudArg("max_directories", "integer", "Maximum folders to list (1..200).", 50, false),
			oxiCloudArg("limit", "integer", "Page size (1..100).", 25, false),
			oxiCloudArg("offset", "integer", "Result offset (0..1000).", 0, false),
		},
	},
	{
		name: "oxicloud_calendars_list", description: "List the logged-in user's CalDAV calendar collections with usable collection paths.",
		prefix: "Error listing OxiCloud calendars", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{},
	},
	{
		name: "oxicloud_events_find", description: "Find CalDAV events with resource paths and ETags for later update or delete.",
		prefix: "Error finding OxiCloud events", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("calendar_path", "string", "Optional calendar collection path.", "", false),
			oxiCloudArg("uid", "string", "Only events with this UID.", "", false),
			oxiCloudArg("start_date", "string", "First day to include (YYYY-MM-DD).", "", false),
			oxiCloudArg("end_date", "string", "Last day to include (YYYY-MM-DD).", "", false),
			oxiCloudArg("limit", "integer", "Maximum events to return (1..100).", 50, false),
		},
	},
	{
		name: "oxicloud_event_get", description: "Read a raw iCalendar event and its ETag from the logged-in user's CalDAV calendars.",
		prefix: "Error reading OxiCloud event", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{oxiCloudArg("resource_path", "string", "Event resource path ending in .ics.", nil, true)},
	},
	{
		name: "oxicloud_addressbooks_list", description: "List the logged-in user's CardDAV address books with usable collection paths.",
		prefix: "Error listing OxiCloud address books", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{},
	},
	{
		name: "oxicloud_contacts_find", description: "Find CardDAV contacts with resource paths and ETags for later update or delete.",
		prefix: "Error finding OxiCloud contacts", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("addressbook_path", "string", "Optional address book collection path.", "", false),
			oxiCloudArg("query", "string", "Case-insensitive search text.", "", false),
			oxiCloudArg("limit", "integer", "Maximum contacts to return (1..100).", 50, false),
		},
	},
	{
		name: "oxicloud_contact_get", description: "Read a raw vCard contact and its ETag from the logged-in user's CardDAV address books.",
		prefix: "Error reading OxiCloud contact", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{oxiCloudArg("resource_path", "string", "Contact resource path ending in .vcf.", nil, true)},
	},
	{
		name: "oxicloud_contacts_list", description: "List full CardDAV contacts with resource IDs, paths and ETags; filter by contact group (category).",
		prefix: "Error listing OxiCloud contacts", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("addressbook_path", "string", "Optional address book collection path.", "", false),
			oxiCloudArg("group", "string", "Contact group (category) name or id.", "", false),
			oxiCloudArg("category", "string", "Alias for group when group is empty.", "", false),
			oxiCloudArg("query", "string", "Case-insensitive search text.", "", false),
			oxiCloudArg("limit", "integer", "Page size (1..100).", 25, false),
			oxiCloudArg("offset", "integer", "Result offset (0..5000).", 0, false),
		},
	},
	{
		name: "oxicloud_contact_groups_list", description: "List OxiCloud contact groups (categories) per address book with their group IDs.",
		prefix: "Error listing OxiCloud contact groups", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("addressbook_path", "string", "Optional address book collection path.", "", false),
			oxiCloudArg("limit", "integer", "Page size (1..100).", 50, false),
			oxiCloudArg("offset", "integer", "Result offset (0..1000).", 0, false),
		},
	},
	{
		name: "oxicloud_file_stat_get", description: "Get size, content type, modification time and ETag for a WebDAV file (read-only).",
		prefix: "Error stating OxiCloud file", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{oxiCloudArg("path", "string", "Relative WebDAV file path.", nil, true)},
	},
	{
		name: "oxicloud_event_create", description: "Create a CalDAV event with If-None-Match: * and return its UID-based path. resource_name selects the initial PUT URL; OxiCloud subsequently addresses the stored event by its body UID, so the returned path may differ.",
		prefix: "Error creating OxiCloud event", readOnly: false, destructive: false, idempotent: false,
		args: []oxiCloudArgSpec{
			oxiCloudArg("calendar_path", "string", "Calendar collection path.", nil, true),
			oxiCloudArg("summary", "string", "Event title.", nil, true),
			oxiCloudArg("start", "string", "Start date or datetime (ISO-8601).", nil, true),
			oxiCloudArg("end", "string", "Optional end date or datetime (ISO-8601).", "", false),
			oxiCloudArg("description", "string", "Optional plain-text description.", "", false),
			oxiCloudArg("location", "string", "Optional location.", "", false),
			oxiCloudArg("uid", "string", "Optional event UID.", "", false),
			oxiCloudArg("resource_name", "string", "Optional initial PUT name ending in .ics.", "", false),
		},
	},
	{
		name: "oxicloud_event_update", description: "Update event fields in place, preserving unmanaged iCalendar properties; sends If-Match when etag is given.",
		prefix: "Error updating OxiCloud event", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("resource_path", "string", "Event resource path ending in .ics.", nil, true),
			oxiCloudArg("summary", "string|null", "New event title.", nil, false),
			oxiCloudArg("start", "string|null", "New start date or datetime (ISO-8601).", nil, false),
			oxiCloudArg("end", "string|null", "New end date or datetime (ISO-8601).", nil, false),
			oxiCloudArg("description", "string|null", "New plain-text description.", nil, false),
			oxiCloudArg("location", "string|null", "New location.", nil, false),
			oxiCloudArg("etag", "string", "Current ETag; when set, sends If-Match.", "", false),
		},
	},
	{
		name: "oxicloud_event_delete", description: "Delete a CalDAV event, sending If-Match when an ETag is supplied.",
		prefix: "Error deleting OxiCloud event", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("resource_path", "string", "Event resource path ending in .ics.", nil, true),
			oxiCloudArg("etag", "string", "Current ETag; when set, sends If-Match.", "", false),
		},
	},
	{
		name: "oxicloud_contact_create", description: "Create a CardDAV contact with If-None-Match: * and return its UID-based path. resource_name selects the initial PUT URL; OxiCloud subsequently addresses the stored contact by its body UID, so the returned path may differ.",
		prefix: "Error creating OxiCloud contact", readOnly: false, destructive: false, idempotent: false,
		args: []oxiCloudArgSpec{
			oxiCloudArg("addressbook_path", "string", "Address book collection path.", nil, true),
			oxiCloudArg("name", "string", "Full display name (FN).", nil, true),
			oxiCloudArg("email", "string", "Optional email address.", "", false),
			oxiCloudArg("phone", "string", "Optional phone number.", "", false),
			oxiCloudArg("org", "string", "Optional organization.", "", false),
			oxiCloudArg("note", "string", "Optional note.", "", false),
			oxiCloudArg("uid", "string", "Optional contact UID.", "", false),
			oxiCloudArg("resource_name", "string", "Optional initial PUT name ending in .vcf.", "", false),
		},
	},
	{
		name: "oxicloud_contact_update", description: "Update contact fields in place, preserving unmanaged vCard properties; sends If-Match when etag is given.",
		prefix: "Error updating OxiCloud contact", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("resource_path", "string", "Contact resource path ending in .vcf.", nil, true),
			oxiCloudArg("name", "string|null", "New full display name (FN).", nil, false),
			oxiCloudArg("email", "string|null", "New email address.", nil, false),
			oxiCloudArg("phone", "string|null", "New phone number.", nil, false),
			oxiCloudArg("org", "string|null", "New organization.", nil, false),
			oxiCloudArg("note", "string|null", "New note.", nil, false),
			oxiCloudArg("etag", "string", "Current ETag; when set, sends If-Match.", "", false),
		},
	},
	{
		name: "oxicloud_contact_delete", description: "Delete a CardDAV contact, sending If-Match when an ETag is supplied.",
		prefix: "Error deleting OxiCloud contact", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("resource_path", "string", "Contact resource path ending in .vcf.", nil, true),
			oxiCloudArg("etag", "string", "Current ETag; when set, sends If-Match.", "", false),
		},
	},
	{
		name: "oxicloud_file_bytes_create", description: "Create a binary file from strict base64 with If-None-Match: *; never overwrite. Payload bytes must fit the configured webdav_max_bytes limit. mime_type is a plain type/subtype.",
		prefix: "Error writing OxiCloud binary file", readOnly: false, destructive: false, idempotent: false,
		args: []oxiCloudArgSpec{
			oxiCloudArg("path", "string", "Relative WebDAV file path.", nil, true),
			oxiCloudArg("content_base64", "string", "Strict standard base64 payload.", nil, true),
			oxiCloudArg("mime_type", "string", "Plain ASCII media type.", "application/octet-stream", false),
		},
	},
	{
		name: "oxicloud_file_bytes_update", description: "Replace a binary file from strict base64 using a required strong quoted ETag. Sends If-Match, refusing a changed resource. Payload bytes must fit the configured webdav_max_bytes limit; mime_type is a plain type/subtype.",
		prefix: "Error writing OxiCloud binary file", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("path", "string", "Relative WebDAV file path.", nil, true),
			oxiCloudArg("content_base64", "string", "Strict standard base64 payload.", nil, true),
			oxiCloudArg("etag", "string", "Strong quoted ETag from a previous read.", nil, true),
			oxiCloudArg("mime_type", "string", "Plain ASCII media type.", "application/octet-stream", false),
		},
	},
	{
		name: "oxicloud_file_text_create", description: "Create a UTF-8 text file under the WebDAV root with If-None-Match: * (never overwrites).",
		prefix: "Error creating OxiCloud text file", readOnly: false, destructive: false, idempotent: false,
		args: []oxiCloudArgSpec{
			oxiCloudArg("path", "string", "Relative WebDAV file path.", nil, true),
			oxiCloudArg("content", "string", "UTF-8 text content.", nil, true),
		},
	},
	{
		name: "oxicloud_file_text_update", description: "Replace a UTF-8 text file, sending If-Match when an ETag is supplied.",
		prefix: "Error updating OxiCloud text file", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("path", "string", "Relative WebDAV file path.", nil, true),
			oxiCloudArg("content", "string", "UTF-8 text content.", nil, true),
			oxiCloudArg("etag", "string", "Current ETag; when set, sends If-Match.", "", false),
		},
	},
	{
		name: "oxicloud_file_delete", description: "Delete a WebDAV file, sending If-Match when an ETag is supplied.",
		prefix: "Error deleting OxiCloud file", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("path", "string", "Relative WebDAV file path.", nil, true),
			oxiCloudArg("etag", "string", "Current ETag; when set, sends If-Match.", "", false),
		},
	},
	{
		name: "oxicloud_calendar_create", description: "Create a CalDAV calendar with MKCALENDAR inside the user's calendar home (never overwrites).",
		prefix: "Error creating OxiCloud calendar", readOnly: false, destructive: false, idempotent: false,
		args: []oxiCloudArgSpec{
			oxiCloudArg("collection_path", "string", "Target calendar collection path.", nil, true),
			oxiCloudArg("display_name", "string", "Optional calendar display name.", "", false),
		},
	},
	{
		name: "oxicloud_calendar_rename", description: "Set a CalDAV calendar display name with PROPPATCH (metadata only; the URL path is unchanged).",
		prefix: "Error renaming OxiCloud calendar", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("collection_path", "string", "Calendar collection path.", nil, true),
			oxiCloudArg("display_name", "string", "New display name.", nil, true),
		},
	},
	{
		name: "oxicloud_calendar_delete", description: "Delete a CalDAV calendar collection and everything in it (the calendar home itself is protected).",
		prefix: "Error deleting OxiCloud calendar", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{oxiCloudArg("collection_path", "string", "Calendar collection path.", nil, true)},
	},
	{
		name: "oxicloud_addressbook_create", description: "Create a CardDAV address book with an extended MKCOL (never overwrites).",
		prefix: "Error creating OxiCloud address book", readOnly: false, destructive: false, idempotent: false,
		args: []oxiCloudArgSpec{
			oxiCloudArg("collection_path", "string", "Target address book collection path.", nil, true),
			oxiCloudArg("display_name", "string", "Optional address book display name.", "", false),
		},
	},
	{
		name: "oxicloud_addressbook_rename", description: "Set a CardDAV address book display name with PROPPATCH (metadata only; the URL path is unchanged).",
		prefix: "Error renaming OxiCloud address book", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("collection_path", "string", "Address book collection path.", nil, true),
			oxiCloudArg("display_name", "string", "New display name.", nil, true),
		},
	},
	{
		name: "oxicloud_addressbook_delete", description: "Delete a CardDAV address book and its contacts (the address book home itself is protected).",
		prefix: "Error deleting OxiCloud address book", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{oxiCloudArg("collection_path", "string", "Address book collection path.", nil, true)},
	},
	{
		name: "oxicloud_folder_create", description: "Create a WebDAV folder with MKCOL under the user's drive root (never overwrites).",
		prefix: "Error creating OxiCloud folder", readOnly: false, destructive: false, idempotent: false,
		args: []oxiCloudArgSpec{oxiCloudArg("path", "string", "Relative folder path.", nil, true)},
	},
	{
		name: "oxicloud_folder_delete", description: "Delete a WebDAV folder and its contents recursively (the drive root itself is protected).",
		prefix: "Error deleting OxiCloud folder", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{oxiCloudArg("path", "string", "Relative folder path.", nil, true)},
	},
	{
		name: "oxicloud_move", description: "Move or rename a WebDAV file/folder with MOVE; Destination stays on the configured origin and root.",
		prefix: "Error moving OxiCloud file or folder", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("source_path", "string", "Relative source path.", nil, true),
			oxiCloudArg("destination_path", "string", "Relative destination path.", nil, true),
			oxiCloudArg("overwrite", "boolean", "Overwrite an existing destination.", false, false),
		},
	},
	{
		name: "oxicloud_copy", description: "Copy a WebDAV file/folder with COPY; Destination stays on the configured origin and root.",
		prefix: "Error copying OxiCloud file or folder", readOnly: false, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("source_path", "string", "Relative source path.", nil, true),
			oxiCloudArg("destination_path", "string", "Relative destination path.", nil, true),
			oxiCloudArg("overwrite", "boolean", "Overwrite an existing destination.", false, false),
		},
	},
	{
		name: "oxicloud_shares_list", description: "List the logged-in user's OxiCloud share links with their URLs (read-only). Uses GET /api/shares (page/per_page paging). Pass item_id together with item_type (\"file\" or \"folder\") to list only the shares of one item; that upstream variant is unpaged and returns every share of the item.",
		prefix: "Error listing OxiCloud shares", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("item_id", "string", "Optional resource UUID; requires item_type.", "", false),
			oxiCloudArg("item_type", "string", "\"file\" or \"folder\" when item_id is given.", "", false),
			oxiCloudArg("limit", "integer", "Page size (1..100).", 25, false),
			oxiCloudArg("page", "integer", "1-based page number.", 1, false),
		},
	},
	{
		name: "oxicloud_share_create", description: "Create an OxiCloud share link for a file or folder and return its public URL. item_type is \"file\" or \"folder\"; item_id is the resource UUID. password, expires_at (RFC 3339 datetime or epoch seconds) and max_downloads (positive integer, 0 = unlimited) are optional.",
		prefix: "Error creating OxiCloud share", readOnly: false, destructive: false, idempotent: false,
		args: []oxiCloudArgSpec{
			oxiCloudArg("item_id", "string", "Resource UUID.", nil, true),
			oxiCloudArg("item_type", "string", "\"file\" or \"folder\".", nil, true),
			oxiCloudArg("item_name", "string", "Optional display name.", "", false),
			oxiCloudArg("password", "string", "Optional share password.", "", false),
			oxiCloudArg("expires_at", "string", "Optional epoch seconds or ISO-8601/RFC 3339 datetime.", "", false),
			oxiCloudArg("max_downloads", "integer", "Positive download cap; 0 = unlimited.", 0, false),
		},
	},
	{
		name: "oxicloud_share_delete", description: "Revoke an OxiCloud share link by its share ID; the underlying file or folder is kept.",
		prefix: "Error deleting OxiCloud share", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{oxiCloudArg("share_id", "string", "Share UUID.", nil, true)},
	},
	{
		name: "oxicloud_trash_items_list", description: "List the logged-in user's OxiCloud trashed files and folders (cursor-paged, read-only). Uses GET /api/trash/resources. Follow next_cursor until has_more is false; pass the opaque cursor back unchanged and keep order_by and reverse stable across pages (upstream refuses a cursor whose sort changed). order_by is one of expires_at (default), trashed_at, name, type, size; resource_types filters (\"file\", \"folder\" or \"file,folder\").",
		prefix: "Error listing OxiCloud trash", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{
			oxiCloudArg("limit", "integer", "Page size (1..200).", 50, false),
			oxiCloudArg("cursor", "string", "Opaque cursor from next_cursor.", "", false),
			oxiCloudArg("order_by", "string", "expires_at, trashed_at, name, type or size.", "", false),
			oxiCloudArg("resource_types", "string", "\"file\", \"folder\" or \"file,folder\".", "", false),
			oxiCloudArg("reverse", "boolean", "Reverse the sort order.", false, false),
		},
	},
	{
		name: "oxicloud_trash_item_restore", description: "Restore one OxiCloud trashed item to its original location by its trash/resource id.",
		prefix: "Error restoring OxiCloud trash item", readOnly: false, destructive: false, idempotent: false,
		args: []oxiCloudArgSpec{oxiCloudArg("trash_id", "string", "Trashed item UUID.", nil, true)},
	},
	{
		name: "oxicloud_trash_empty", description: "Permanently empty the logged-in user's OxiCloud trash (destroys every trashed item; irreversible).",
		prefix: "Error emptying OxiCloud trash", readOnly: false, destructive: true, idempotent: true,
		args: []oxiCloudArgSpec{},
	},
	{
		name: "oxicloud_file_transfer_info_get", description: "Get authenticated raw upload/download endpoints for a file. Clients transfer bytes outside model context; never paste file base64 into a chat. Open WebUI attachments need the companion file-transfer toolkit.",
		prefix: "", readOnly: true, destructive: false, idempotent: true,
		args: []oxiCloudArgSpec{oxiCloudArg("path", "string", "Relative WebDAV file path.", nil, true)},
	},
}

// RegisterOxiCloud registers the per-user OxiCloud tools for the /mcp/pim
// service catalog.
func RegisterOxiCloud(cat *catalog.Catalog, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) *catalog.Catalog {
	RegisterCredentialSpec("oxicloud", "OxiCloud", "app_password")
	if ServiceBaseURL(cfg, "oxicloud") == "" || !HasAnyUserFor(cfg, credStore, "oxicloud", "app_password") {
		return cat
	}
	maxBytes := oxiCloudDefaultWebDAVMax
	if value, ok := IntValue(ServiceSetting(cfg, "oxicloud", "webdav_max_bytes")); ok && value > 0 {
		maxBytes = value
	}
	adapter := &oxiCloudAdapter{
		cfg:         cfg,
		creds:       credStore,
		client:      httpClient,
		baseURL:     ServiceBaseURL(cfg, "oxicloud"),
		webdavRoot:  strings.TrimRight(oxiCloudServiceString(cfg, "webdav_path", oxiCloudDefaultWebDAVPath), "/"),
		caldavRoot:  strings.TrimRight(oxiCloudServiceString(cfg, "caldav_path", oxiCloudDefaultCalDAVPath), "/"),
		carddavRoot: strings.TrimRight(oxiCloudServiceString(cfg, "carddav_path", oxiCloudDefaultCardDAVPath), "/"),
		maxBytes:    maxBytes,
		maxChars:    MaxChars(cfg),
	}
	tools := make([]catalog.ToolDef, 0, len(oxiCloudToolSpecs))
	for _, spec := range oxiCloudToolSpecs {
		spec := spec
		tools = append(tools, Tool(
			spec.name, spec.description,
			spec.readOnly, spec.destructive, spec.idempotent, true,
			oxiCloudToolSchema(spec.args),
			func(ctx context.Context, args map[string]any) (any, error) {
				bound, err := oxiCloudBindArgs(spec.args, args)
				if err != nil {
					return nil, err
				}
				username, password, err := adapter.auth(ctx)
				if err != nil {
					return nil, err
				}
				result, err := adapter.run(ctx, spec.name, username, password, bound)
				if err != nil {
					if spec.prefix == "" {
						return nil, err
					}
					return spec.prefix + ": " + limits.SanitizeError(err, password), nil
				}
				return result, nil
			},
		))
	}
	return AppendTools(cat, tools...)
}

func oxiCloudServiceString(cfg *config.AppConfig, key, def string) string {
	value := ServiceSetting(cfg, "oxicloud", key)
	if value == nil {
		return def
	}
	text, ok := ValueString(value)
	if !ok || strings.TrimSpace(text) == "" {
		return def
	}
	return strings.TrimSpace(text)
}

func oxiCloudMinInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func oxiCloudMaxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func oxiCloudInt64OrNil(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func oxiCloudNilIfEmpty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func oxiCloudEventField(event map[string]string, key string) any {
	if value, ok := event[key]; ok {
		return value
	}
	return nil
}

// ---------------------------------------------------------------------------
// Tool dispatch
// ---------------------------------------------------------------------------

func (o *oxiCloudAdapter) run(ctx context.Context, name, username, password string, a *oxiCloudArgs) (any, error) {
	switch name {
	case "oxicloud_events_list":
		return o.eventsList(ctx, username, password, a)
	case "oxicloud_contacts_search":
		return o.contactsSearch(ctx, username, password, a)
	case "oxicloud_files_list":
		return o.filesList(ctx, username, password, a)
	case "oxicloud_file_text_read":
		return o.fileTextRead(ctx, username, password, a)
	case "oxicloud_file_bytes_read":
		return o.fileBytesRead(ctx, username, password, a)
	case "oxicloud_files_search":
		return o.filesSearch(ctx, username, password, a)
	case "oxicloud_calendars_list":
		return o.calendarsList(ctx, username, password)
	case "oxicloud_events_find":
		return o.eventsFind(ctx, username, password, a)
	case "oxicloud_event_get":
		return o.eventGet(ctx, username, password, a)
	case "oxicloud_addressbooks_list":
		return o.addressbooksList(ctx, username, password)
	case "oxicloud_contacts_find":
		return o.contactsFind(ctx, username, password, a)
	case "oxicloud_contact_get":
		return o.contactGet(ctx, username, password, a)
	case "oxicloud_contacts_list":
		return o.contactsList(ctx, username, password, a)
	case "oxicloud_contact_groups_list":
		return o.contactGroupsList(ctx, username, password, a)
	case "oxicloud_file_stat_get":
		return o.fileStatGet(ctx, username, password, a)
	case "oxicloud_event_create":
		return o.eventCreate(ctx, username, password, a)
	case "oxicloud_event_update":
		return o.eventUpdate(ctx, username, password, a)
	case "oxicloud_event_delete":
		return o.eventDelete(ctx, username, password, a)
	case "oxicloud_contact_create":
		return o.contactCreate(ctx, username, password, a)
	case "oxicloud_contact_update":
		return o.contactUpdate(ctx, username, password, a)
	case "oxicloud_contact_delete":
		return o.contactDelete(ctx, username, password, a)
	case "oxicloud_file_bytes_create":
		return o.fileBytesCreate(ctx, username, password, a)
	case "oxicloud_file_bytes_update":
		return o.fileBytesUpdate(ctx, username, password, a)
	case "oxicloud_file_text_create":
		return o.fileTextCreate(ctx, username, password, a)
	case "oxicloud_file_text_update":
		return o.fileTextUpdate(ctx, username, password, a)
	case "oxicloud_file_delete":
		return o.fileDelete(ctx, username, password, a)
	case "oxicloud_calendar_create":
		return o.calendarCreate(ctx, username, password, a)
	case "oxicloud_calendar_rename":
		return o.calendarRename(ctx, username, password, a)
	case "oxicloud_calendar_delete":
		return o.calendarDelete(ctx, username, password, a)
	case "oxicloud_addressbook_create":
		return o.addressbookCreate(ctx, username, password, a)
	case "oxicloud_addressbook_rename":
		return o.addressbookRename(ctx, username, password, a)
	case "oxicloud_addressbook_delete":
		return o.addressbookDelete(ctx, username, password, a)
	case "oxicloud_folder_create":
		return o.folderCreate(ctx, username, password, a)
	case "oxicloud_folder_delete":
		return o.folderDelete(ctx, username, password, a)
	case "oxicloud_move":
		return o.moveOrCopy(ctx, username, password, a, "MOVE")
	case "oxicloud_copy":
		return o.moveOrCopy(ctx, username, password, a, "COPY")
	case "oxicloud_shares_list":
		return o.sharesList(ctx, username, password, a)
	case "oxicloud_share_create":
		return o.shareCreate(ctx, username, password, a)
	case "oxicloud_share_delete":
		return o.shareDelete(ctx, username, password, a)
	case "oxicloud_trash_items_list":
		return o.trashItemsList(ctx, username, password, a)
	case "oxicloud_trash_item_restore":
		return o.trashItemRestore(ctx, username, password, a)
	case "oxicloud_trash_empty":
		return o.trashEmpty(ctx, username, password)
	case "oxicloud_file_transfer_info_get":
		return o.transferInfo(ctx, username, password, a)
	}
	return nil, NewValueError("unknown OxiCloud tool")
}

// ---------------------------------------------------------------------------
// CalDAV reads
// ---------------------------------------------------------------------------

func (o *oxiCloudAdapter) eventsList(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	today := time.Now().UTC()
	startYMD := strings.TrimSpace(a.str("start_date"))
	if startYMD == "" {
		startYMD = today.Format("2006-01-02")
	}
	endYMD := strings.TrimSpace(a.str("end_date"))
	if endYMD == "" {
		endYMD = today.AddDate(0, 0, 7).Format("2006-01-02")
	}
	startICS := strings.ReplaceAll(startYMD, "-", "") + "T000000Z"
	endICS := strings.ReplaceAll(endYMD, "-", "") + "T235959Z"
	reportXML := `<?xml version="1.0" encoding="utf-8" ?>
<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop><d:getetag/><c:calendar-data/></d:prop>
  <c:filter>
    <c:comp-filter name="VCALENDAR">
      <c:comp-filter name="VEVENT">
        <c:time-range start="` + startICS + `" end="` + endICS + `"/>
      </c:comp-filter>
    </c:comp-filter>
  </c:filter>
</c:calendar-query>`

	targets := []string{}
	if strings.TrimSpace(a.str("calendar_path")) != "" {
		targets = append(targets, strings.TrimSpace(a.str("calendar_path")))
	} else {
		discovered, err := o.discoverCollections(ctx, username, password, o.discoveryRoots(username, o.caldavRoot), "calendar", true)
		if err != nil {
			return nil, err
		}
		targets = append(targets, discovered...)
	}
	if len(targets) > 10 {
		targets = targets[:10]
	}
	headers := http.Header{"Depth": {"1"}, "Content-Type": {"application/xml; charset=utf-8"}}
	events := []map[string]string{}
	for _, target := range targets {
		resp, err := o.request(ctx, username, password, "REPORT", target, nil, headers, []byte(reportXML), true)
		if err != nil {
			return nil, err
		}
		if err := resp.EnsureSuccess(); err != nil {
			return nil, err
		}
		responses, err := oxiCloudParseReportResponses(string(resp.Body))
		if err != nil {
			return nil, err
		}
		for _, response := range responses {
			if len(response.Propstats) == 0 {
				continue
			}
			data := response.Propstats[0].Prop.CalendarData
			if data == "" {
				continue
			}
			for _, event := range oxiCloudParseICSEvents(data) {
				if oxiCloudEventInRange(event, startYMD, endYMD) {
					events = append(events, event)
				}
			}
		}
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i]["dtstart"] < events[j]["dtstart"] })
	if len(events) > 50 {
		events = events[:50]
	}
	eventValues := make([]any, 0, len(events))
	for _, event := range events {
		eventValues = append(eventValues, event)
	}
	return FormatJSON(map[string]any{
		"start":             startYMD,
		"end":               endYMD,
		"calendars_queried": len(targets),
		"count":             len(events),
		"events":            eventValues,
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) contactsSearch(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	query := strings.ToLower(strings.TrimSpace(a.str("query")))
	targets := []string{}
	if strings.TrimSpace(a.str("addressbook_path")) != "" {
		targets = append(targets, strings.TrimSpace(a.str("addressbook_path")))
	} else {
		discovered, err := o.discoverCollections(ctx, username, password, o.discoveryRoots(username, o.carddavRoot), "addressbook", true)
		if err != nil {
			return nil, err
		}
		targets = append(targets, discovered...)
	}
	if len(targets) > 10 {
		targets = targets[:10]
	}
	headers := http.Header{"Depth": {"1"}, "Content-Type": {"application/xml; charset=utf-8"}}
	matches := []map[string]any{}
	for _, target := range targets {
		resp, err := o.request(ctx, username, password, "REPORT", target, nil, headers, []byte(oxiCloudAddressbookQueryBody), true)
		if err != nil {
			return nil, err
		}
		if err := resp.EnsureSuccess(); err != nil {
			return nil, err
		}
		responses, err := oxiCloudParseReportResponses(string(resp.Body))
		if err != nil {
			return nil, err
		}
		for _, response := range responses {
			if len(response.Propstats) == 0 {
				continue
			}
			data := response.Propstats[0].Prop.AddressData
			if data == "" {
				continue
			}
			for _, card := range oxiCloudParseVCards(data) {
				haystack := strings.ToLower(strings.Join([]string{
					oxiCloudStrOrEmpty(card["name"]),
					oxiCloudStrOrEmpty(card["org"]),
					strings.Join(oxiCloudStringSliceValue(card["emails"]), " "),
					strings.Join(oxiCloudStringSliceValue(card["phones"]), " "),
					oxiCloudStrOrEmpty(card["note"]),
				}, " "))
				if query == "" || strings.Contains(haystack, query) {
					matches = append(matches, card)
				}
			}
		}
	}
	if len(matches) > 30 {
		matches = matches[:30]
	}
	contactValues := make([]any, 0, len(matches))
	for _, match := range matches {
		contactValues = append(contactValues, match)
	}
	return FormatJSON(map[string]any{
		"query":                a.str("query"),
		"addressbooks_queried": len(targets),
		"count":                len(matches),
		"contacts":             contactValues,
	}, o.maxChars), nil
}

func oxiCloudStringSliceValue(value any) []string {
	if values, ok := value.([]string); ok {
		return values
	}
	return nil
}

func (o *oxiCloudAdapter) calendarsList(ctx context.Context, username, password string) (any, error) {
	collections, err := o.listedCollections(ctx, username, password, o.discoveryRoots(username, o.caldavRoot), "calendar", o.caldavRoot, "calendar collection path", false)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(collections))
	for _, collection := range collections {
		out = append(out, map[string]any{"path": collection.Path, "name": collection.Name})
	}
	return FormatJSON(map[string]any{"count": len(out), "calendars": out}, o.maxChars), nil
}

func (o *oxiCloudAdapter) eventsFind(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	uidWant, err := oxiCloudSingleLine(a.str("uid"), "uid", 128, false)
	if err != nil {
		return nil, err
	}
	startYMD, err := oxiCloudSingleLine(a.str("start_date"), "start_date", 32, false)
	if err != nil {
		return nil, err
	}
	if startYMD == "" {
		startYMD = "0000-01-01"
	}
	endYMD, err := oxiCloudSingleLine(a.str("end_date"), "end_date", 32, false)
	if err != nil {
		return nil, err
	}
	if endYMD == "" {
		endYMD = "9999-12-31"
	}
	if startYMD != "0000-01-01" && !oxiCloudDateOnlyRE.MatchString(startYMD) {
		return nil, NewValueError("start_date must be YYYY-MM-DD.")
	}
	if endYMD != "9999-12-31" && !oxiCloudDateOnlyRE.MatchString(endYMD) {
		return nil, NewValueError("end_date must be YYYY-MM-DD.")
	}
	cap := oxiCloudMaxInt(1, oxiCloudMinInt(a.intv("limit", 50), 100))
	targets := []string{}
	if strings.TrimSpace(a.str("calendar_path")) != "" {
		target, err := oxiCloudCollectionTarget(a.str("calendar_path"), o.caldavRoot, "calendar_path")
		if err != nil {
			return nil, err
		}
		targets = append(targets, target)
	} else {
		collections, err := o.listedCollections(ctx, username, password, o.discoveryRoots(username, o.caldavRoot), "calendar", o.caldavRoot, "calendar collection path", false)
		if err != nil {
			return nil, err
		}
		for _, collection := range collections {
			targets = append(targets, collection.Path)
		}
	}
	if len(targets) > 10 {
		targets = targets[:10]
	}
	headers := http.Header{"Depth": {"1"}, "Content-Type": {"application/xml; charset=utf-8"}}
	found := []map[string]any{}
	for _, target := range targets {
		resp, err := o.request(ctx, username, password, "REPORT", oxiCloudQuote(target, "/"), nil, headers, []byte(oxiCloudCalendarQueryBody), false)
		if err != nil {
			return nil, err
		}
		if err := resp.EnsureSuccess(); err != nil {
			return nil, err
		}
		responses, err := oxiCloudParseReportResponses(string(resp.Body))
		if err != nil {
			return nil, err
		}
		for _, response := range responses {
			var etag, data string
			if len(response.Propstats) > 0 {
				etag = strings.TrimSpace(response.Propstats[0].Prop.ETag)
				data = response.Propstats[0].Prop.CalendarData
			}
			if response.Href == "" || data == "" {
				continue
			}
			resourcePath, err := oxiCloudResourceTarget(oxiCloudServerHrefPath(response.Href), o.caldavRoot, ".ics", "event resource path")
			if err != nil {
				continue
			}
			for _, event := range oxiCloudParseICSEvents(data) {
				if uidWant != "" && event["uid"] != uidWant {
					continue
				}
				if !oxiCloudEventInRange(event, startYMD, endYMD) {
					continue
				}
				found = append(found, map[string]any{
					"resource_path": resourcePath,
					"etag":          oxiCloudNilIfEmpty(etag),
					"uid":           oxiCloudEventField(event, "uid"),
					"summary":       oxiCloudEventField(event, "summary"),
					"dtstart":       oxiCloudEventField(event, "dtstart"),
					"dtend":         oxiCloudEventField(event, "dtend"),
					"location":      oxiCloudEventField(event, "location"),
					"calendar_path": target,
				})
				if len(found) >= cap {
					break
				}
			}
			if len(found) >= cap {
				break
			}
		}
		if len(found) >= cap {
			break
		}
	}
	values := make([]any, 0, len(found))
	for _, event := range found {
		values = append(values, event)
	}
	return FormatJSON(map[string]any{"count": len(found), "limit": cap, "events": values}, o.maxChars), nil
}

func (o *oxiCloudAdapter) eventGet(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudResourceTarget(a.str("resource_path"), o.caldavRoot, ".ics", "resource_path")
	if err != nil {
		return nil, err
	}
	content, etag, err := o.fetchDAVText(ctx, username, password, oxiCloudQuote(target, "/"), o.maxBytes, ".ics")
	if err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{
		"resource_path": target,
		"etag":          oxiCloudNilIfEmpty(etag),
		"content":       limits.TruncateText(content, o.maxChars),
	}, o.maxChars), nil
}

// ---------------------------------------------------------------------------
// CardDAV reads
// ---------------------------------------------------------------------------

func (o *oxiCloudAdapter) addressbooksList(ctx context.Context, username, password string) (any, error) {
	books, err := o.listedCollections(ctx, username, password, o.discoveryRoots(username, o.carddavRoot), "addressbook", o.carddavRoot, "address book path", false)
	if err != nil {
		return nil, err
	}
	enriched := []any{}
	for _, book := range books {
		entry := map[string]any{"path": book.Path, "name": book.Name, "id": nil}
		if id, err := oxiCloudCollectionIDFromPath(book.Path, o.carddavRoot, "address book path"); err == nil {
			entry["id"] = id
		}
		enriched = append(enriched, entry)
	}
	return FormatJSON(map[string]any{"count": len(enriched), "addressbooks": enriched}, o.maxChars), nil
}

func (o *oxiCloudAdapter) contactsFind(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	queryValue, err := oxiCloudSingleLine(a.str("query"), "query", 200, false)
	if err != nil {
		return nil, err
	}
	query := strings.ToLower(queryValue)
	cap := oxiCloudMaxInt(1, oxiCloudMinInt(a.intv("limit", 50), 100))
	targets := []string{}
	if strings.TrimSpace(a.str("addressbook_path")) != "" {
		target, err := oxiCloudCollectionTarget(a.str("addressbook_path"), o.carddavRoot, "addressbook_path")
		if err != nil {
			return nil, err
		}
		targets = append(targets, target)
	} else {
		books, err := o.listedCollections(ctx, username, password, o.discoveryRoots(username, o.carddavRoot), "addressbook", o.carddavRoot, "address book path", false)
		if err != nil {
			return nil, err
		}
		for _, book := range books {
			targets = append(targets, book.Path)
		}
	}
	if len(targets) > 10 {
		targets = targets[:10]
	}
	headers := http.Header{"Depth": {"1"}, "Content-Type": {"application/xml; charset=utf-8"}}
	found := []map[string]any{}
	for _, target := range targets {
		resp, err := o.request(ctx, username, password, "REPORT", oxiCloudQuote(target, "/"), nil, headers, []byte(oxiCloudAddressbookQueryBody), false)
		if err != nil {
			return nil, err
		}
		if err := resp.EnsureSuccess(); err != nil {
			return nil, err
		}
		responses, err := oxiCloudParseReportResponses(string(resp.Body))
		if err != nil {
			return nil, err
		}
		for _, response := range responses {
			var etag, data string
			if len(response.Propstats) > 0 {
				etag = strings.TrimSpace(response.Propstats[0].Prop.ETag)
				data = response.Propstats[0].Prop.AddressData
			}
			if response.Href == "" || data == "" {
				continue
			}
			resourcePath, err := oxiCloudResourceTarget(oxiCloudServerHrefPath(response.Href), o.carddavRoot, ".vcf", "contact resource path")
			if err != nil {
				continue
			}
			for _, card := range oxiCloudParseVCards(data) {
				haystack := strings.ToLower(strings.Join([]string{
					oxiCloudStrOrEmpty(card["name"]),
					oxiCloudStrOrEmpty(card["org"]),
					strings.Join(oxiCloudStringSliceValue(card["emails"]), " "),
					strings.Join(oxiCloudStringSliceValue(card["phones"]), " "),
					oxiCloudStrOrEmpty(card["note"]),
				}, " "))
				if query != "" && !strings.Contains(haystack, query) {
					continue
				}
				found = append(found, map[string]any{
					"resource_path":    resourcePath,
					"etag":             oxiCloudNilIfEmpty(etag),
					"name":             card["name"],
					"org":              card["org"],
					"emails":           card["emails"],
					"phones":           card["phones"],
					"addressbook_path": target,
				})
				if len(found) >= cap {
					break
				}
			}
			if len(found) >= cap {
				break
			}
		}
		if len(found) >= cap {
			break
		}
	}
	values := make([]any, 0, len(found))
	for _, contact := range found {
		values = append(values, contact)
	}
	return FormatJSON(map[string]any{"count": len(found), "limit": cap, "contacts": values}, o.maxChars), nil
}

func (o *oxiCloudAdapter) contactGet(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudResourceTarget(a.str("resource_path"), o.carddavRoot, ".vcf", "resource_path")
	if err != nil {
		return nil, err
	}
	content, etag, err := o.fetchDAVText(ctx, username, password, oxiCloudQuote(target, "/"), o.maxBytes, ".vcf")
	if err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{
		"resource_path": target,
		"etag":          oxiCloudNilIfEmpty(etag),
		"content":       limits.TruncateText(content, o.maxChars),
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) contactBooks(ctx context.Context, username, password, addressbookPath string) ([]oxiCloudCollection, error) {
	if strings.TrimSpace(addressbookPath) != "" {
		target, err := oxiCloudCollectionTarget(addressbookPath, o.carddavRoot, "addressbook_path")
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimRight(target, "/")
		name := trimmed
		if index := strings.LastIndexByte(trimmed, '/'); index >= 0 {
			name = trimmed[index+1:]
		}
		return []oxiCloudCollection{{Path: target, Name: name}}, nil
	}
	return o.listedCollections(ctx, username, password, o.discoveryRoots(username, o.carddavRoot), "addressbook", o.carddavRoot, "address book path", true)
}

func (o *oxiCloudAdapter) contactsList(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	query, err := oxiCloudSingleLine(a.str("query"), "query", 200, false)
	if err != nil {
		return nil, err
	}
	groupSource := a.str("group")
	if groupSource == "" {
		groupSource = a.str("category")
	}
	groupFilter, err := oxiCloudSingleLine(groupSource, "group", 128, false)
	if err != nil {
		return nil, err
	}
	pageLimit := oxiCloudMaxInt(1, oxiCloudMinInt(a.intv("limit", 25), 100))
	pageOffset := oxiCloudMaxInt(0, oxiCloudMinInt(a.intv("offset", 0), 5000))
	books, err := o.contactBooks(ctx, username, password, a.str("addressbook_path"))
	if err != nil {
		return nil, err
	}
	if len(books) == 0 {
		return nil, NewValueError("No CardDAV address books were discovered for this user.")
	}
	if len(books) > 10 {
		books = books[:10]
	}
	contacts := []map[string]any{}
	seen := map[string]bool{}
	var total *int
	scanTruncated := false
	groupsMatched := 0
	groupFiltered := groupFilter != ""

	collect := func(rows []map[string]any, book oxiCloudCollection, bookID string) {
		for _, row := range rows {
			if query != "" && !strings.Contains(oxiCloudContactHaystack(row), strings.ToLower(query)) {
				continue
			}
			idText := PyString(FirstTruthy(row["id"], row["uid"], ""))
			key := bookID + "\x00" + idText
			if seen[key] {
				continue
			}
			seen[key] = true
			contacts = append(contacts, oxiCloudContactSummary(row, o.carddavRoot, bookID, book.Path))
		}
	}

	page := []map[string]any{}
	hasMore := false
	nextOffset := 0
	switch {
	case groupFilter != "":
		wanted := strings.ToLower(groupFilter)
		type groupCandidate struct {
			item   map[string]any
			book   oxiCloudCollection
			bookID string
		}
		candidates := []groupCandidate{}
		for _, book := range books {
			bookID, err := oxiCloudCollectionIDFromPath(book.Path, o.carddavRoot, "addressbook_path")
			if err != nil {
				return nil, err
			}
			groups, err := o.restList(ctx, username, password, "/api/address-books/"+oxiCloudQuote(bookID, "")+"/groups", "listing contact groups", nil)
			if err != nil {
				return nil, err
			}
			for _, item := range groups {
				name := oxiCloudStrOrEmpty(item["name"])
				if oxiCloudStrOrEmpty(item["id"]) == groupFilter || strings.ToLower(name) == wanted {
					candidates = append(candidates, groupCandidate{item: item, book: book, bookID: bookID})
				}
			}
		}
		groupsMatched = len(candidates)
		if len(candidates) == 0 {
			available := []string{}
			for _, book := range books {
				bookID, err := oxiCloudCollectionIDFromPath(book.Path, o.carddavRoot, "addressbook_path")
				if err != nil {
					return nil, err
				}
				groups, err := o.restList(ctx, username, password, "/api/address-books/"+oxiCloudQuote(bookID, "")+"/groups", "listing contact groups", nil)
				if err != nil {
					return nil, err
				}
				for _, group := range groups {
					available = append(available, oxiCloudStrOrEmpty(group["name"]))
				}
			}
			unique := []string{}
			seenNames := map[string]bool{}
			for _, name := range available {
				if name == "" || seenNames[name] {
					continue
				}
				seenNames[name] = true
				unique = append(unique, name)
			}
			sort.Strings(unique)
			if len(unique) > 20 {
				unique = unique[:20]
			}
			names := "none"
			if len(unique) > 0 {
				names = strings.Join(unique, ", ")
			}
			return nil, NewValueError("contact group '%s' was not found; available groups: %s", groupFilter, names)
		}
		for _, candidate := range candidates {
			groupID := oxiCloudStrOrEmpty(candidate.item["id"])
			rows, err := o.restList(ctx, username, password, "/api/address-books/"+oxiCloudQuote(candidate.bookID, "")+"/groups/"+oxiCloudQuote(groupID, "")+"/contacts", "listing contacts in the group", nil)
			if err != nil {
				return nil, err
			}
			collect(rows, candidate.book, candidate.bookID)
		}
		totalValue := len(contacts)
		total = &totalValue
		page = oxiCloudSliceContacts(contacts, pageOffset, pageLimit)
		hasMore = pageOffset+len(page) < totalValue
	case strings.TrimSpace(a.str("addressbook_path")) != "":
		book := books[0]
		bookID, err := oxiCloudCollectionIDFromPath(book.Path, o.carddavRoot, "addressbook_path")
		if err != nil {
			return nil, err
		}
		params := url.Values{}
		params.Set("limit", strconv.Itoa(pageLimit+1))
		params.Set("offset", strconv.Itoa(pageOffset))
		if query != "" {
			params.Set("search", query)
		}
		rows, err := o.restList(ctx, username, password, "/api/address-books/"+oxiCloudQuote(bookID, "")+"/contacts", "listing contacts", params)
		if err != nil {
			return nil, err
		}
		limited := rows
		if len(limited) > pageLimit {
			limited = limited[:pageLimit]
		}
		collect(limited, book, bookID)
		page = contacts
		hasMore = len(rows) > pageLimit
	default:
		cap := oxiCloudMinInt(500, pageOffset+pageLimit+1)
		for _, book := range books {
			bookID, err := oxiCloudCollectionIDFromPath(book.Path, o.carddavRoot, "addressbook_path")
			if err != nil {
				return nil, err
			}
			params := url.Values{}
			params.Set("limit", strconv.Itoa(cap))
			if query != "" {
				params.Set("search", query)
			}
			rows, err := o.restList(ctx, username, password, "/api/address-books/"+oxiCloudQuote(bookID, "")+"/contacts", "listing contacts", params)
			if err != nil {
				return nil, err
			}
			if len(rows) >= cap {
				scanTruncated = true
			}
			collect(rows, book, bookID)
		}
		if !scanTruncated {
			totalValue := len(contacts)
			total = &totalValue
		}
		page = oxiCloudSliceContacts(contacts, pageOffset, pageLimit)
		hasMore = pageOffset+len(page) < len(contacts) || scanTruncated
	}
	if hasMore {
		nextOffset = pageOffset + len(page)
	}
	var nextValue any
	if hasMore {
		nextValue = nextOffset
	}
	values := make([]any, 0, len(page))
	for _, contact := range page {
		values = append(values, contact)
	}
	return FormatJSON(map[string]any{
		"addressbook_path": oxiCloudNilIfEmpty(strings.TrimSpace(a.str("addressbook_path"))),
		"group":            oxiCloudNilIfEmpty(groupFilter),
		"group_filtered":   groupFiltered,
		"groups_matched":   groupsMatched,
		"query":            oxiCloudNilIfEmpty(query),
		"count":            len(page),
		"offset":           pageOffset,
		"limit":            pageLimit,
		"total":            oxiCloudIntOrNil(total),
		"has_more":         hasMore,
		"next_offset":      nextValue,
		"books_queried":    len(books),
		"scan_truncated":   scanTruncated,
		"contacts":         values,
	}, o.maxChars), nil
}

func oxiCloudSliceContacts(contacts []map[string]any, offset, limit int) []map[string]any {
	if offset >= len(contacts) {
		return []map[string]any{}
	}
	end := offset + limit
	if end > len(contacts) {
		end = len(contacts)
	}
	return contacts[offset:end]
}

func oxiCloudIntOrNil(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}

func (o *oxiCloudAdapter) contactGroupsList(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	pageLimit := oxiCloudMaxInt(1, oxiCloudMinInt(a.intv("limit", 50), 100))
	pageOffset := oxiCloudMaxInt(0, oxiCloudMinInt(a.intv("offset", 0), 1000))
	books, err := o.contactBooks(ctx, username, password, a.str("addressbook_path"))
	if err != nil {
		return nil, err
	}
	if len(books) == 0 {
		return nil, NewValueError("No CardDAV address books were discovered for this user.")
	}
	if len(books) > 10 {
		books = books[:10]
	}
	groups := []map[string]any{}
	for _, book := range books {
		bookID, err := oxiCloudCollectionIDFromPath(book.Path, o.carddavRoot, "addressbook_path")
		if err != nil {
			return nil, err
		}
		if bookID == "system" {
			continue
		}
		rows, err := o.restList(ctx, username, password, "/api/address-books/"+oxiCloudQuote(bookID, "")+"/groups", "listing contact groups", nil)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			groups = append(groups, oxiCloudGroupSummary(row, book.Path))
		}
	}
	page := []map[string]any{}
	if pageOffset < len(groups) {
		end := pageOffset + pageLimit
		if end > len(groups) {
			end = len(groups)
		}
		page = groups[pageOffset:end]
	}
	values := make([]any, 0, len(page))
	for _, group := range page {
		values = append(values, group)
	}
	hasMore := pageOffset+len(page) < len(groups)
	var nextValue any
	if hasMore {
		nextValue = pageOffset + len(page)
	}
	return FormatJSON(map[string]any{
		"addressbook_path": oxiCloudNilIfEmpty(strings.TrimSpace(a.str("addressbook_path"))),
		"count":            len(page),
		"total":            len(groups),
		"offset":           pageOffset,
		"limit":            pageLimit,
		"has_more":         hasMore,
		"next_offset":      nextValue,
		"books_queried":    len(books),
		"groups":           values,
	}, o.maxChars), nil
}

// ---------------------------------------------------------------------------
// WebDAV reads
// ---------------------------------------------------------------------------

func (o *oxiCloudAdapter) filesList(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	rel, err := oxiCloudSafeRelPath(a.str("path"))
	if err != nil {
		return nil, err
	}
	target := o.webdavRoot + "/"
	if rel != "" {
		target = o.webdavRoot + "/" + oxiCloudQuote(rel, "/")
	}
	headers := http.Header{"Depth": {"1"}, "Content-Type": {"application/xml; charset=utf-8"}}
	resp, err := o.request(ctx, username, password, "PROPFIND", target, nil, headers, []byte(oxiCloudPropfindBody), true)
	if err != nil {
		return nil, err
	}
	if err := resp.EnsureSuccess(); err != nil {
		return nil, err
	}
	entries, err := oxiCloudParsePropfindEntries(string(resp.Body))
	if err != nil {
		return nil, err
	}
	if len(entries) > 0 && strings.TrimRight(entries[0].Href, "/") == strings.TrimRight(oxiCloudUnquote(target), "/") {
		entries = entries[1:]
	}
	if len(entries) > 100 {
		entries = entries[:100]
	}
	out := make([]any, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.output())
	}
	return FormatJSON(map[string]any{"path": "/" + rel, "count": len(out), "entries": out}, o.maxChars), nil
}

func oxiCloudTextPayload(rel string, content string, byteOffset int, nextOffset int, hasMore bool, total *int64, capChars int, bytesReturned int, etag string, rangeSupported bool) map[string]any {
	mode := "local-slice"
	if rangeSupported {
		mode = "range"
	}
	var nextValue any
	if hasMore {
		nextValue = nextOffset
	}
	return map[string]any{
		"path":            "/" + rel,
		"content":         content,
		"offset":          byteOffset,
		"next_offset":     nextValue,
		"has_more":        hasMore,
		"truncated":       hasMore,
		"eof":             !hasMore,
		"total_bytes":     oxiCloudInt64OrNil(total),
		"chars_returned":  RuneLen(content),
		"bytes_returned":  bytesReturned,
		"limit_chars":     capChars,
		"etag":            oxiCloudNilIfEmpty(etag),
		"range_supported": rangeSupported,
		"pagination_mode": mode,
	}
}

func (o *oxiCloudAdapter) fileTextRead(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	rel, err := oxiCloudSafeRelPath(a.str("path"))
	if err != nil {
		return nil, err
	}
	if rel == "" {
		return "Error: file path is required.", nil
	}
	if !limits.IsAllowedTextFile(rel, "") {
		return fmt.Sprintf("Refused: '%s' is not an allowed text file extension (read-only text guard).", rel), nil
	}
	target := o.webdavRoot + "/" + oxiCloudQuote(rel, "/")
	capChars := oxiCloudMaxInt(256, oxiCloudMinInt(a.intv("limit_chars", 6000), o.maxChars))
	byteOffset := a.intv("offset", 0)
	if byteOffset < 0 || byteOffset > oxiCloudMaxByteOffset {
		return fmt.Sprintf("Error: offset must be between 0 and %d.", oxiCloudMaxByteOffset), nil
	}
	span := oxiCloudMinInt(o.maxBytes, capChars*4+16)
	budget := oxiCloudMaxInt(512, o.maxChars-256)
	probeBack := 0
	if byteOffset > 0 {
		probeBack = 3
	}
	window, err := o.byteWindow(ctx, username, password, target, byteOffset, span, o.maxBytes, probeBack)
	if err != nil {
		var rangeErr *oxiCloudRangeNotSatisfiable
		if errors.As(err, &rangeErr) {
			if rangeErr.total != nil && int64(byteOffset) >= *rangeErr.total {
				return fmt.Sprintf("Error: offset %d is at or beyond the end of the file (%d bytes).", byteOffset, *rangeErr.total), nil
			}
			return fmt.Sprintf("Error: the backend could not satisfy byte range %d+; chunked reads require a backend that supports HTTP Range.", byteOffset), nil
		}
		return nil, err
	}
	contentType := window.contentType
	if !limits.IsAllowedTextFile(rel, contentType) {
		return fmt.Sprintf("Refused: content-type '%s' is not text.", contentType), nil
	}
	data := window.data
	index := int64(byteOffset) - window.dataStart
	if index < 0 {
		return nil, NewValueError("upstream returned a byte window that does not cover the requested offset")
	}
	if window.total != nil && int64(byteOffset) > *window.total {
		return fmt.Sprintf("Error: offset %d is beyond the end of the file (%d bytes).", byteOffset, *window.total), nil
	}
	if index >= int64(len(data)) {
		if window.total != nil && int64(byteOffset) == *window.total {
			mode := "local-slice"
			if window.rangeSupported {
				mode = "range"
			}
			return FormatJSON(map[string]any{
				"path":            "/" + rel,
				"content":         "",
				"offset":          byteOffset,
				"next_offset":     nil,
				"has_more":        false,
				"truncated":       false,
				"eof":             true,
				"total_bytes":     oxiCloudInt64OrNil(window.total),
				"chars_returned":  0,
				"etag":            oxiCloudNilIfEmpty(window.etag),
				"range_supported": window.rangeSupported,
				"pagination_mode": mode,
			}, o.maxChars), nil
		}
		return nil, NewValueError("offset %d is beyond the returned byte window; restart from offset 0 or use the previous next_offset.", byteOffset)
	}
	if byteOffset > 0 && (data[index]&0xC0) == 0x80 {
		return fmt.Sprintf("Error: offset %d is not on a UTF-8 character boundary; use the next_offset reported by the previous page.", byteOffset), nil
	}
	text, _, err := oxiCloudDecodeCompleteUTF8(data[index:])
	if err != nil {
		return nil, err
	}
	availBytes := len(data) - int(index)
	if text == "" && (window.total == nil || *window.total == 0) && availBytes == 0 {
		return "Refused: upstream resource is empty.", nil
	}
	payloadFor := func(chars int) (map[string]any, int, bool) {
		runes := []rune(text)
		if chars > len(runes) {
			chars = len(runes)
		}
		content := string(runes[:chars])
		returnedBytes := len(content)
		nextOffset := byteOffset + returnedBytes
		hasMore := false
		if window.total != nil {
			hasMore = int64(nextOffset) < *window.total
		} else {
			windowFull := len(data) >= span+probeBack
			hasMore = returnedBytes < availBytes || windowFull
		}
		return oxiCloudTextPayload(rel, content, byteOffset, nextOffset, hasMore, window.total, capChars, returnedBytes, window.etag, window.rangeSupported), nextOffset, hasMore
	}
	chars := capChars
	for {
		body, _, _ := payloadFor(chars)
		rendered := oxiCloudJSONIndent(body)
		if RuneLen(rendered) <= budget {
			return rendered, nil
		}
		if chars <= 64 {
			return "Error: the output character budget is too small to return even 64 characters.", nil
		}
		step := oxiCloudMaxInt(64, (RuneLen(rendered)-budget)/2)
		chars = oxiCloudMaxInt(64, chars-step)
	}
}

func (o *oxiCloudAdapter) fileBytesRead(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	rel, err := oxiCloudStrictRelPath(a.str("path"))
	if err != nil {
		return nil, err
	}
	byteOffset := a.intv("offset", 0)
	if byteOffset < 0 || byteOffset > oxiCloudMaxByteOffset {
		return fmt.Sprintf("Error: offset must be between 0 and %d.", oxiCloudMaxByteOffset), nil
	}
	requested := oxiCloudMaxInt(1, oxiCloudMinInt(a.intv("length", oxiCloudDefaultBinaryChunk), oxiCloudMaxBinaryChunk))
	budget := oxiCloudMaxInt(512, o.maxChars-1200)
	maxChunk := oxiCloudMaxInt(128, budget*3/4)
	want := oxiCloudMinInt(requested, maxChunk)
	target := o.webdavRoot + "/" + oxiCloudQuote(rel, "/")
	window, err := o.byteWindow(ctx, username, password, target, byteOffset, want, o.maxBytes, 0)
	if err != nil {
		var rangeErr *oxiCloudRangeNotSatisfiable
		if errors.As(err, &rangeErr) {
			if rangeErr.total != nil && int64(byteOffset) >= *rangeErr.total {
				return fmt.Sprintf("Error: offset %d is at or beyond the end of the file (%d bytes).", byteOffset, *rangeErr.total), nil
			}
			return "Error: the backend could not satisfy the requested byte range; chunked downloads require a backend that supports HTTP Range.", nil
		}
		return nil, err
	}
	data := window.data
	index := int64(byteOffset) - window.dataStart
	if index < 0 {
		return nil, NewValueError("upstream returned a byte window that does not cover the requested offset")
	}
	if window.total != nil && int64(byteOffset) > *window.total {
		return fmt.Sprintf("Error: offset %d is beyond the end of the file (%d bytes).", byteOffset, *window.total), nil
	}
	chunk := []byte{}
	if index >= int64(len(data)) {
		if window.total == nil || int64(byteOffset) != *window.total {
			return nil, NewValueError("offset %d is beyond the returned byte window; restart from offset 0 or use the previous next_offset.", byteOffset)
		}
	} else {
		end := index + int64(want)
		if end > int64(len(data)) {
			end = int64(len(data))
		}
		chunk = data[index:end]
	}
	nextOffset := byteOffset + len(chunk)
	hasMore := false
	if window.total != nil {
		hasMore = int64(nextOffset) < *window.total
	} else {
		hasMore = len(chunk) >= want
	}
	contentType := strings.TrimSpace(strings.SplitN(window.contentType, ";", 2)[0])
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	var nextValue any
	if hasMore {
		nextValue = nextOffset
	}
	mode := "local-slice"
	if window.rangeSupported {
		mode = "range"
	}
	payload := map[string]any{
		"path":             "/" + rel,
		"filename":         oxiCloudLastPathSegment(rel),
		"mime_type":        contentType,
		"etag":             oxiCloudNilIfEmpty(window.etag),
		"offset":           byteOffset,
		"next_offset":      nextValue,
		"has_more":         hasMore,
		"eof":              !hasMore,
		"total_bytes":      oxiCloudInt64OrNil(window.total),
		"length":           len(chunk),
		"requested_length": requested,
		"encoding":         "base64",
		"content_base64":   base64.StdEncoding.EncodeToString(chunk),
		"range_supported":  window.rangeSupported,
		"pagination_mode":  mode,
	}
	rendered := oxiCloudJSONIndent(payload)
	if RuneLen(rendered) > o.maxChars {
		return "Error: the encoded chunk does not fit the output budget; request a smaller length.", nil
	}
	return rendered, nil
}

func oxiCloudLastPathSegment(value string) string {
	if index := strings.LastIndexByte(value, '/'); index >= 0 {
		return value[index+1:]
	}
	return value
}

func (o *oxiCloudAdapter) filesSearch(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	nameQuery, err := oxiCloudSingleLine(a.str("query"), "query", 128, true)
	if err != nil {
		return nil, err
	}
	nameQuery = strings.ToLower(nameQuery)
	rel := ""
	if strings.TrimSpace(a.str("path")) != "" {
		rel, err = oxiCloudStrictRelPath(a.str("path"))
		if err != nil {
			return nil, err
		}
	}
	depthLimit := oxiCloudMaxInt(1, oxiCloudMinInt(a.intv("max_depth", 3), oxiCloudSearchMaxDepth))
	directoryLimit := oxiCloudMaxInt(1, oxiCloudMinInt(a.intv("max_directories", 50), oxiCloudSearchMaxDirectories))
	pageLimit := oxiCloudMaxInt(1, oxiCloudMinInt(a.intv("limit", 25), oxiCloudSearchMaxLimit))
	pageOffset := oxiCloudMaxInt(0, oxiCloudMinInt(a.intv("offset", 0), oxiCloudSearchMaxOffset))
	need := pageOffset + pageLimit + 1
	scope := "/" + rel
	if rel == "" {
		scope = "/"
	}

	type searchDir struct {
		rel   string
		depth int
	}
	queue := []searchDir{{rel: rel, depth: 0}}
	matches := []map[string]any{}
	directoriesScanned := 0
	entriesScanned := 0
	depthLimited := false
	headers := http.Header{"Depth": {"1"}, "Content-Type": {"application/xml; charset=utf-8"}}

	for len(queue) > 0 && directoriesScanned < directoryLimit && len(matches) < need {
		if entriesScanned >= oxiCloudSearchMaxEntries {
			break
		}
		current := queue[0]
		queue = queue[1:]
		target := o.webdavRoot + "/"
		if current.rel != "" {
			target = o.webdavRoot + "/" + oxiCloudQuote(current.rel, "/") + "/"
		}
		resp, err := o.request(ctx, username, password, "PROPFIND", target, nil, headers, []byte(oxiCloudPropfindBody), true)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusNotFound {
			if current.rel == rel {
				return nil, NewValueError("search scope '%s' was not found", scope)
			}
			continue
		}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusMethodNotAllowed {
			if current.rel == rel {
				return nil, NewValueError("search scope '%s' cannot be listed (HTTP %d)", scope, resp.StatusCode)
			}
			continue
		}
		if err := resp.EnsureSuccess(); err != nil {
			return nil, err
		}
		directoriesScanned++
		selfPath := strings.TrimRight(oxiCloudUnquote(target), "/")
		entries, err := oxiCloudParsePropfindEntries(string(resp.Body))
		if err != nil {
			return nil, err
		}
		type childEntry struct {
			rel   string
			entry oxiCloudDAVEntry
		}
		children := []childEntry{}
		for _, entry := range entries {
			href := entry.Href
			if href == "" || strings.TrimRight(href, "/") == selfPath {
				continue
			}
			inside, err := oxiCloudRequireWithin(href, o.webdavRoot, "search result path")
			if err != nil {
				continue
			}
			childRel := strings.TrimLeft(inside, "/")
			rootTrim := strings.Trim(o.webdavRoot, "/")
			if childRel != rootTrim && !strings.HasPrefix(childRel, rootTrim+"/") {
				continue
			}
			childRel = strings.TrimLeft(strings.TrimPrefix(childRel, rootTrim), "/")
			if childRel == "" {
				continue
			}
			if oxiCloudDirname(childRel) != current.rel {
				continue
			}
			children = append(children, childEntry{rel: childRel, entry: entry})
		}
		sort.SliceStable(children, func(i, j int) bool { return children[i].rel < children[j].rel })
		for _, child := range children {
			entriesScanned++
			if entriesScanned > oxiCloudSearchMaxEntries {
				break
			}
			childName := oxiCloudLastPathSegment(child.rel)
			if strings.Contains(strings.ToLower(childName), nameQuery) {
				matches = append(matches, map[string]any{
					"path":         "/" + child.rel,
					"name":         childName,
					"is_dir":       child.entry.IsDir,
					"size":         oxiCloudInt64OrNil(child.entry.Size),
					"content_type": oxiCloudNilIfEmpty(child.entry.ContentType),
					"modified":     oxiCloudNilIfEmpty(child.entry.Modified),
					"etag":         oxiCloudNilIfEmpty(child.entry.ETag),
				})
				if len(matches) >= need {
					break
				}
			}
			if child.entry.IsDir {
				if current.depth+1 < depthLimit {
					queue = append(queue, searchDir{rel: child.rel, depth: current.depth + 1})
				} else {
					depthLimited = true
				}
			}
		}
		if len(matches) >= need {
			break
		}
	}

	page := []map[string]any{}
	if pageOffset < len(matches) {
		end := pageOffset + pageLimit
		if end > len(matches) {
			end = len(matches)
		}
		page = matches[pageOffset:end]
	}
	hasMore := len(matches) > pageOffset+len(page)
	stoppedReason := "complete"
	if hasMore {
		stoppedReason = "page_full"
	} else if len(queue) > 0 && (directoriesScanned >= directoryLimit || entriesScanned >= oxiCloudSearchMaxEntries) {
		stoppedReason = "budget"
	}
	scanTruncated := stoppedReason == "budget"
	var nextValue any
	if hasMore {
		nextValue = pageOffset + len(page)
	}
	values := make([]any, 0, len(page))
	for _, match := range page {
		values = append(values, match)
	}
	return FormatJSON(map[string]any{
		"query":               strings.TrimSpace(a.str("query")),
		"scope":               scope,
		"max_depth":           depthLimit,
		"max_directories":     directoryLimit,
		"directories_scanned": directoriesScanned,
		"entries_scanned":     entriesScanned,
		"offset":              pageOffset,
		"limit":               pageLimit,
		"count":               len(page),
		"matches_found":       len(matches),
		"has_more":            hasMore,
		"next_offset":         nextValue,
		"scan_truncated":      scanTruncated,
		"depth_limited":       depthLimited,
		"scope_complete":      stoppedReason == "complete" && !depthLimited,
		"stopped_reason":      stoppedReason,
		"results":             values,
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) fileStatGet(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	rel, err := oxiCloudStrictRelPath(a.str("path"))
	if err != nil {
		return nil, err
	}
	target := o.webdavRoot + "/" + oxiCloudQuote(rel, "/")
	headers := http.Header{"Depth": {"0"}, "Content-Type": {"application/xml; charset=utf-8"}}
	resp, err := o.request(ctx, username, password, "PROPFIND", target, nil, headers, []byte(oxiCloudPropfindBody), false)
	if err != nil {
		return nil, err
	}
	if err := resp.EnsureSuccess(); err != nil {
		return nil, err
	}
	entries, err := oxiCloudParsePropfindEntries(string(resp.Body))
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, NewValueError("Upstream returned no properties for this path.")
	}
	entry := entries[0]
	return FormatJSON(map[string]any{
		"path":         "/" + rel,
		"etag":         oxiCloudNilIfEmpty(entry.ETag),
		"size":         oxiCloudInt64OrNil(entry.Size),
		"content_type": oxiCloudNilIfEmpty(entry.ContentType),
		"modified":     oxiCloudNilIfEmpty(entry.Modified),
		"is_dir":       entry.IsDir,
	}, o.maxChars), nil
}

// ---------------------------------------------------------------------------
// CalDAV writes
// ---------------------------------------------------------------------------

func (o *oxiCloudAdapter) eventCreate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	collection, err := oxiCloudCollectionTarget(a.str("calendar_path"), o.caldavRoot, "calendar_path")
	if err != nil {
		return nil, err
	}
	title, err := oxiCloudSingleLine(a.str("summary"), "summary", 512, true)
	if err != nil {
		return nil, err
	}
	description, err := oxiCloudMultiline(a.str("description"), "description", 4096)
	if err != nil {
		return nil, err
	}
	location, err := oxiCloudSingleLine(a.str("location"), "location", 512, false)
	if err != nil {
		return nil, err
	}
	eventUID, err := oxiCloudSingleLine(a.str("uid"), "uid", 128, false)
	if err != nil {
		return nil, err
	}
	if eventUID == "" {
		eventUID = oxiCloudUUID4String() + "@ilnmors-mcp"
	}
	canonicalPath, err := oxiCloudUIDResourcePath(collection, eventUID, ".ics", o.caldavRoot)
	if err != nil {
		return nil, err
	}
	name, err := oxiCloudResourceName(a.str("resource_name"), ".ics")
	if err != nil {
		return nil, err
	}
	body, err := oxiCloudBuildICS(title, a.str("start"), a.str("end"), description, location, eventUID)
	if err != nil {
		return nil, err
	}
	if len([]byte(body)) > o.maxBytes {
		return nil, NewValueError("event body exceeds the %d-byte text limit.", o.maxBytes)
	}
	target := strings.TrimRight(collection, "/") + "/" + oxiCloudQuote(name, "")
	headers := http.Header{
		"Content-Type":  {"text/calendar; charset=utf-8"},
		"If-None-Match": {"*"},
	}
	resp, err := o.request(ctx, username, password, http.MethodPut, oxiCloudQuote(target, "/"), nil, headers, []byte(body), false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "create event", 200, 201, 204); err != nil {
		return nil, err
	}
	etag, err := oxiCloudETagValue(resp.Header.Get("ETag"))
	if err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{
		"created":       true,
		"resource_path": canonicalPath,
		"uid":           eventUID,
		"etag":          oxiCloudNilIfEmpty(etag),
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) eventUpdate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudResourceTarget(a.str("resource_path"), o.caldavRoot, ".ics", "resource_path")
	if err != nil {
		return nil, err
	}
	if !a.has("summary") && !a.has("start") && !a.has("end") && !a.has("description") && !a.has("location") {
		return nil, NewValueError("Provide at least one field to update.")
	}
	replacements := &oxiCloudEventReplacements{}
	if a.has("summary") {
		value, err := oxiCloudSingleLine(a.str("summary"), "summary", 512, true)
		if err != nil {
			return nil, err
		}
		replacements.set("SUMMARY", "SUMMARY:"+oxiCloudICSEscape(value))
	}
	if a.has("start") {
		value, params, err := oxiCloudICSDateTime(a.str("start"), "start")
		if err != nil {
			return nil, err
		}
		replacements.set("DTSTART", "DTSTART"+params+":"+value)
	}
	if a.has("end") {
		value, params, err := oxiCloudICSDateTime(a.str("end"), "end")
		if err != nil {
			return nil, err
		}
		replacements.set("DTEND", "DTEND"+params+":"+value)
	}
	if a.has("description") {
		value, err := oxiCloudMultiline(a.str("description"), "description", 4096)
		if err != nil {
			return nil, err
		}
		replacements.set("DESCRIPTION", "DESCRIPTION:"+oxiCloudICSEscape(value))
	}
	if a.has("location") {
		value, err := oxiCloudSingleLine(a.str("location"), "location", 512, false)
		if err != nil {
			return nil, err
		}
		replacements.set("LOCATION", "LOCATION:"+oxiCloudICSEscape(value))
	}
	headers := http.Header{"Content-Type": {"text/calendar; charset=utf-8"}}
	match, err := oxiCloudETagValue(a.str("etag"))
	if err != nil {
		return nil, err
	}
	if match != "" {
		headers.Set("If-Match", match)
	}
	davTarget := oxiCloudQuote(target, "/")
	current, currentETag, err := o.fetchDAVText(ctx, username, password, davTarget, o.maxBytes, ".ics")
	if err != nil {
		return nil, err
	}
	updated, err := oxiCloudReplaceEventProps(current, replacements)
	if err != nil {
		return nil, err
	}
	if len([]byte(updated)) > o.maxBytes {
		return nil, NewValueError("event body exceeds the %d-byte text limit.", o.maxBytes)
	}
	resp, err := o.request(ctx, username, password, http.MethodPut, davTarget, nil, headers, []byte(updated), false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "update event", 200, 201, 204); err != nil {
		return nil, err
	}
	newETag, err := oxiCloudETagValue(resp.Header.Get("ETag"))
	if err != nil {
		return nil, err
	}
	if newETag == "" {
		newETag = currentETag
	}
	return FormatJSON(map[string]any{
		"updated":       true,
		"resource_path": target,
		"etag":          oxiCloudNilIfEmpty(newETag),
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) eventDelete(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudResourceTarget(a.str("resource_path"), o.caldavRoot, ".ics", "resource_path")
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	match, err := oxiCloudETagValue(a.str("etag"))
	if err != nil {
		return nil, err
	}
	if match != "" {
		headers.Set("If-Match", match)
	}
	resp, err := o.request(ctx, username, password, http.MethodDelete, oxiCloudQuote(target, "/"), nil, headers, nil, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "delete event", 200, 201, 204); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"deleted": true, "resource_path": target}, o.maxChars), nil
}

func (o *oxiCloudAdapter) calendarCreate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudCollectionMutationTarget(a.str("collection_path"), o.caldavRoot, username, "collection_path")
	if err != nil {
		return nil, err
	}
	name, err := oxiCloudSingleLine(a.str("display_name"), "display_name", 256, false)
	if err != nil {
		return nil, err
	}
	if name == "" {
		trimmed := strings.TrimRight(target, "/")
		name = oxiCloudLastPathSegment(trimmed)
	}
	headers := http.Header{"Content-Type": {"application/xml; charset=utf-8"}}
	resp, err := o.request(ctx, username, password, "MKCALENDAR", oxiCloudQuote(target, "/"), nil, headers, oxiCloudMkCalendarXML(name), false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckCreateResponse(resp, "create calendar"); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{
		"created":        true,
		"requested_path": target,
		"display_name":   name,
		"note":           "OxiCloud assigns the new calendar id; run oxicloud_calendars_list to read the created collection path.",
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) calendarRename(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudCollectionMutationTarget(a.str("collection_path"), o.caldavRoot, username, "collection_path")
	if err != nil {
		return nil, err
	}
	name, err := oxiCloudSingleLine(a.str("display_name"), "display_name", 256, true)
	if err != nil {
		return nil, err
	}
	headers := http.Header{"Content-Type": {"application/xml; charset=utf-8"}}
	resp, err := o.request(ctx, username, password, "PROPPATCH", oxiCloudQuote(target, "/"), nil, headers, oxiCloudPropPatchDisplayNameXML(name), false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "rename calendar", 200, 204, 207); err != nil {
		return nil, err
	}
	if resp.StatusCode == 207 {
		if err := oxiCloudCheckMultistatus(resp, "rename calendar"); err != nil {
			return nil, err
		}
	}
	return FormatJSON(map[string]any{"updated": true, "collection_path": target, "display_name": name}, o.maxChars), nil
}

func (o *oxiCloudAdapter) calendarDelete(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudCollectionMutationTarget(a.str("collection_path"), o.caldavRoot, username, "collection_path")
	if err != nil {
		return nil, err
	}
	resp, err := o.request(ctx, username, password, http.MethodDelete, oxiCloudQuote(target, "/"), nil, nil, nil, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "delete calendar", 200, 204, 207); err != nil {
		return nil, err
	}
	if resp.StatusCode == 207 {
		if err := oxiCloudCheckMultistatus(resp, "delete calendar"); err != nil {
			return nil, err
		}
	}
	return FormatJSON(map[string]any{"deleted": true, "collection_path": target}, o.maxChars), nil
}

// ---------------------------------------------------------------------------
// CardDAV writes
// ---------------------------------------------------------------------------

func (o *oxiCloudAdapter) contactCreate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	collection, err := oxiCloudCollectionTarget(a.str("addressbook_path"), o.carddavRoot, "addressbook_path")
	if err != nil {
		return nil, err
	}
	fullName, err := oxiCloudSingleLine(a.str("name"), "name", 512, true)
	if err != nil {
		return nil, err
	}
	email, err := oxiCloudSingleLine(a.str("email"), "email", 320, false)
	if err != nil {
		return nil, err
	}
	phone, err := oxiCloudSingleLine(a.str("phone"), "phone", 128, false)
	if err != nil {
		return nil, err
	}
	org, err := oxiCloudSingleLine(a.str("org"), "org", 512, false)
	if err != nil {
		return nil, err
	}
	note, err := oxiCloudMultiline(a.str("note"), "note", 4096)
	if err != nil {
		return nil, err
	}
	cardUID, err := oxiCloudSingleLine(a.str("uid"), "uid", 128, false)
	if err != nil {
		return nil, err
	}
	if cardUID == "" {
		cardUID = oxiCloudUUID4String()
	}
	canonicalPath, err := oxiCloudUIDResourcePath(collection, cardUID, ".vcf", o.carddavRoot)
	if err != nil {
		return nil, err
	}
	resource, err := oxiCloudResourceName(a.str("resource_name"), ".vcf")
	if err != nil {
		return nil, err
	}
	lines := []string{
		"BEGIN:VCARD",
		"VERSION:4.0",
		"UID:" + oxiCloudVCardEscape(cardUID),
		"FN:" + oxiCloudVCardEscape(fullName),
	}
	if org != "" {
		lines = append(lines, "ORG:"+oxiCloudVCardEscape(org))
	}
	if email != "" {
		lines = append(lines, "EMAIL:"+oxiCloudVCardEscape(email))
	}
	if phone != "" {
		lines = append(lines, "TEL:"+oxiCloudVCardEscape(phone))
	}
	if note != "" {
		lines = append(lines, "NOTE:"+oxiCloudVCardEscape(note))
	}
	lines = append(lines, "END:VCARD")
	body := strings.Join(lines, "\r\n") + "\r\n"
	if len([]byte(body)) > o.maxBytes {
		return nil, NewValueError("contact body exceeds the %d-byte text limit.", o.maxBytes)
	}
	target := strings.TrimRight(collection, "/") + "/" + oxiCloudQuote(resource, "")
	headers := http.Header{
		"Content-Type":  {"text/vcard; charset=utf-8"},
		"If-None-Match": {"*"},
	}
	resp, err := o.request(ctx, username, password, http.MethodPut, oxiCloudQuote(target, "/"), nil, headers, []byte(body), false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "create contact", 200, 201, 204); err != nil {
		return nil, err
	}
	etag, err := oxiCloudETagValue(resp.Header.Get("ETag"))
	if err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{
		"created":       true,
		"resource_path": canonicalPath,
		"uid":           cardUID,
		"etag":          oxiCloudNilIfEmpty(etag),
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) contactUpdate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudResourceTarget(a.str("resource_path"), o.carddavRoot, ".vcf", "resource_path")
	if err != nil {
		return nil, err
	}
	if !a.has("name") && !a.has("email") && !a.has("phone") && !a.has("org") && !a.has("note") {
		return nil, NewValueError("Provide at least one field to update.")
	}
	replacements := &oxiCloudCardReplacements{}
	if a.has("name") {
		value, err := oxiCloudSingleLine(a.str("name"), "name", 512, true)
		if err != nil {
			return nil, err
		}
		replacements.set("FN", []string{oxiCloudVCardEscape(value)})
	}
	if a.has("email") {
		value, err := oxiCloudSingleLine(a.str("email"), "email", 320, false)
		if err != nil {
			return nil, err
		}
		values := []string{}
		if value != "" {
			values = append(values, oxiCloudVCardEscape(value))
		}
		replacements.set("EMAIL", values)
	}
	if a.has("phone") {
		value, err := oxiCloudSingleLine(a.str("phone"), "phone", 128, false)
		if err != nil {
			return nil, err
		}
		values := []string{}
		if value != "" {
			values = append(values, oxiCloudVCardEscape(value))
		}
		replacements.set("TEL", values)
	}
	if a.has("org") {
		value, err := oxiCloudSingleLine(a.str("org"), "org", 512, false)
		if err != nil {
			return nil, err
		}
		values := []string{}
		if value != "" {
			values = append(values, oxiCloudVCardEscape(value))
		}
		replacements.set("ORG", values)
	}
	if a.has("note") {
		value, err := oxiCloudMultiline(a.str("note"), "note", 4096)
		if err != nil {
			return nil, err
		}
		values := []string{}
		if value != "" {
			values = append(values, oxiCloudVCardEscape(value))
		}
		replacements.set("NOTE", values)
	}
	headers := http.Header{"Content-Type": {"text/vcard; charset=utf-8"}}
	match, err := oxiCloudETagValue(a.str("etag"))
	if err != nil {
		return nil, err
	}
	if match != "" {
		headers.Set("If-Match", match)
	}
	davTarget := oxiCloudQuote(target, "/")
	current, currentETag, err := o.fetchDAVText(ctx, username, password, davTarget, o.maxBytes, ".vcf")
	if err != nil {
		return nil, err
	}
	if _, ok := replacements.values["FN"]; !ok {
		cards := oxiCloudParseVCards(current)
		if len(cards) > 0 {
			if existing := oxiCloudStrOrEmpty(cards[0]["name"]); existing != "" {
				replacements.set("FN", []string{oxiCloudVCardEscape(existing)})
			}
		}
	}
	updated, err := oxiCloudReplaceVCardProps(current, replacements)
	if err != nil {
		return nil, err
	}
	if len([]byte(updated)) > o.maxBytes {
		return nil, NewValueError("contact body exceeds the %d-byte text limit.", o.maxBytes)
	}
	resp, err := o.request(ctx, username, password, http.MethodPut, davTarget, nil, headers, []byte(updated), false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "update contact", 200, 201, 204); err != nil {
		return nil, err
	}
	newETag, err := oxiCloudETagValue(resp.Header.Get("ETag"))
	if err != nil {
		return nil, err
	}
	if newETag == "" {
		newETag = currentETag
	}
	return FormatJSON(map[string]any{
		"updated":       true,
		"resource_path": target,
		"etag":          oxiCloudNilIfEmpty(newETag),
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) contactDelete(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudResourceTarget(a.str("resource_path"), o.carddavRoot, ".vcf", "resource_path")
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	match, err := oxiCloudETagValue(a.str("etag"))
	if err != nil {
		return nil, err
	}
	if match != "" {
		headers.Set("If-Match", match)
	}
	resp, err := o.request(ctx, username, password, http.MethodDelete, oxiCloudQuote(target, "/"), nil, headers, nil, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "delete contact", 200, 201, 204); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"deleted": true, "resource_path": target}, o.maxChars), nil
}

func (o *oxiCloudAdapter) addressbookCreate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudCollectionMutationTarget(a.str("collection_path"), o.carddavRoot, username, "collection_path")
	if err != nil {
		return nil, err
	}
	name, err := oxiCloudSingleLine(a.str("display_name"), "display_name", 256, false)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = oxiCloudLastPathSegment(strings.TrimRight(target, "/"))
	}
	headers := http.Header{"Content-Type": {"application/xml; charset=utf-8"}}
	resp, err := o.request(ctx, username, password, "MKCOL", oxiCloudQuote(target, "/"), nil, headers, oxiCloudMkAddressbookXML(name), false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckCreateResponse(resp, "create address book"); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{
		"created":        true,
		"requested_path": target,
		"display_name":   name,
		"note":           "OxiCloud assigns the new address book id; run oxicloud_addressbooks_list to read the created collection path.",
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) addressbookRename(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudCollectionMutationTarget(a.str("collection_path"), o.carddavRoot, username, "collection_path")
	if err != nil {
		return nil, err
	}
	name, err := oxiCloudSingleLine(a.str("display_name"), "display_name", 256, true)
	if err != nil {
		return nil, err
	}
	headers := http.Header{"Content-Type": {"application/xml; charset=utf-8"}}
	resp, err := o.request(ctx, username, password, "PROPPATCH", oxiCloudQuote(target, "/"), nil, headers, oxiCloudPropPatchDisplayNameXML(name), false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "rename address book", 200, 204, 207); err != nil {
		return nil, err
	}
	if resp.StatusCode == 207 {
		if err := oxiCloudCheckMultistatus(resp, "rename address book"); err != nil {
			return nil, err
		}
	}
	return FormatJSON(map[string]any{"updated": true, "collection_path": target, "display_name": name}, o.maxChars), nil
}

func (o *oxiCloudAdapter) addressbookDelete(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	target, err := oxiCloudCollectionMutationTarget(a.str("collection_path"), o.carddavRoot, username, "collection_path")
	if err != nil {
		return nil, err
	}
	resp, err := o.request(ctx, username, password, http.MethodDelete, oxiCloudQuote(target, "/"), nil, nil, nil, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "delete address book", 200, 204, 207); err != nil {
		return nil, err
	}
	if resp.StatusCode == 207 {
		if err := oxiCloudCheckMultistatus(resp, "delete address book"); err != nil {
			return nil, err
		}
	}
	return FormatJSON(map[string]any{"deleted": true, "collection_path": target}, o.maxChars), nil
}

// ---------------------------------------------------------------------------
// WebDAV writes
// ---------------------------------------------------------------------------

func (o *oxiCloudAdapter) fileBytesCreate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	return o.writeBinaryFile(ctx, username, password, a.str("path"), a.str("content_base64"), a.str("mime_type"), nil)
}

func (o *oxiCloudAdapter) fileBytesUpdate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	etag := a.str("etag")
	return o.writeBinaryFile(ctx, username, password, a.str("path"), a.str("content_base64"), a.str("mime_type"), &etag)
}

func (o *oxiCloudAdapter) writeBinaryFile(ctx context.Context, username, password, pathValue, contentBase64, mimeType string, etag *string) (any, error) {
	rel, err := oxiCloudStrictRelPath(pathValue)
	if err != nil {
		return nil, err
	}
	encodedLimit := 4 * ((o.maxBytes + 2) / 3)
	if len(contentBase64) > encodedLimit {
		return nil, NewValueError("content_base64 exceeds the %d-character encoded input limit.", encodedLimit)
	}
	for i := 0; i < len(contentBase64); i++ {
		ch := contentBase64[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '+' || ch == '/' || ch == '=' {
			continue
		}
		return nil, NewValueError("content_base64 must be strict standard base64 without whitespace.")
	}
	data, decodeErr := base64.StdEncoding.Strict().DecodeString(contentBase64)
	if decodeErr != nil {
		return nil, NewValueError("content_base64 must be strict standard base64 without whitespace.")
	}
	if base64.StdEncoding.EncodeToString(data) != contentBase64 {
		return nil, NewValueError("content_base64 must use canonical base64 padding.")
	}
	if len(data) > o.maxBytes {
		return nil, NewValueError("binary content exceeds the %d-byte limit.", o.maxBytes)
	}
	if len(mimeType) > 255 || !oxiCloudMimeTypeRE.MatchString(mimeType) {
		return nil, NewValueError("mime_type must be a plain ASCII type/subtype without parameters or control characters.")
	}
	headers := http.Header{"Content-Type": {mimeType}}
	if etag == nil {
		headers.Set("If-None-Match", "*")
	} else {
		match, err := oxiCloudETagValue(*etag)
		if err != nil {
			return nil, err
		}
		if match == "" || match == "*" || !oxiCloudStrongEtagRE.MatchString(match) {
			return nil, NewValueError("etag must be a specific strong quoted ETag from a previous read.")
		}
		headers.Set("If-Match", match)
	}
	target := o.webdavRoot + "/" + oxiCloudQuote(rel, "/")
	resp, err := o.request(ctx, username, password, http.MethodPut, target, nil, headers, data, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "write binary file", 200, 201, 204); err != nil {
		return nil, err
	}
	newETag, err := oxiCloudETagValue(resp.Header.Get("ETag"))
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	return FormatJSON(map[string]any{
		"path":   "/" + rel,
		"etag":   oxiCloudNilIfEmpty(newETag),
		"bytes":  len(data),
		"sha256": hex.EncodeToString(digest[:]),
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) fileTextCreate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	rel, err := oxiCloudStrictRelPath(a.str("path"))
	if err != nil {
		return nil, err
	}
	if !limits.IsAllowedTextFile(rel, "") {
		return nil, NewValueError("'%s' is not an allowed text file extension.", rel)
	}
	data, err := oxiCloudTextContent(a.str("content"), "content", o.maxBytes)
	if err != nil {
		return nil, err
	}
	target := o.webdavRoot + "/" + oxiCloudQuote(rel, "/")
	headers := http.Header{
		"Content-Type":  {"text/plain; charset=utf-8"},
		"If-None-Match": {"*"},
	}
	resp, err := o.request(ctx, username, password, http.MethodPut, target, nil, headers, data, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "create text file", 200, 201, 204); err != nil {
		return nil, err
	}
	etag, err := oxiCloudETagValue(resp.Header.Get("ETag"))
	if err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"created": true, "path": "/" + rel, "etag": oxiCloudNilIfEmpty(etag)}, o.maxChars), nil
}

func (o *oxiCloudAdapter) fileTextUpdate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	rel, err := oxiCloudStrictRelPath(a.str("path"))
	if err != nil {
		return nil, err
	}
	if !limits.IsAllowedTextFile(rel, "") {
		return nil, NewValueError("'%s' is not an allowed text file extension.", rel)
	}
	data, err := oxiCloudTextContent(a.str("content"), "content", o.maxBytes)
	if err != nil {
		return nil, err
	}
	target := o.webdavRoot + "/" + oxiCloudQuote(rel, "/")
	headers := http.Header{"Content-Type": {"text/plain; charset=utf-8"}}
	match, err := oxiCloudETagValue(a.str("etag"))
	if err != nil {
		return nil, err
	}
	if match != "" {
		headers.Set("If-Match", match)
	}
	resp, err := o.request(ctx, username, password, http.MethodPut, target, nil, headers, data, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "update text file", 200, 201, 204); err != nil {
		return nil, err
	}
	newETag, err := oxiCloudETagValue(resp.Header.Get("ETag"))
	if err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"updated": true, "path": "/" + rel, "etag": oxiCloudNilIfEmpty(newETag)}, o.maxChars), nil
}

func (o *oxiCloudAdapter) fileDelete(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	rel, err := oxiCloudStrictRelPath(a.str("path"))
	if err != nil {
		return nil, err
	}
	target := o.webdavRoot + "/" + oxiCloudQuote(rel, "/")
	headers := http.Header{}
	match, err := oxiCloudETagValue(a.str("etag"))
	if err != nil {
		return nil, err
	}
	if match != "" {
		headers.Set("If-Match", match)
	}
	resp, err := o.request(ctx, username, password, http.MethodDelete, target, nil, headers, nil, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "delete file", 200, 201, 204); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"deleted": true, "path": "/" + rel}, o.maxChars), nil
}

func (o *oxiCloudAdapter) folderCreate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	rel, err := oxiCloudMutableWebDAVRel(a.str("path"))
	if err != nil {
		return nil, err
	}
	target := o.webdavRoot + "/" + oxiCloudQuote(rel, "/") + "/"
	resp, err := o.request(ctx, username, password, "MKCOL", target, nil, nil, nil, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckCreateResponse(resp, "create folder"); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"created": true, "path": "/" + rel}, o.maxChars), nil
}

func (o *oxiCloudAdapter) folderDelete(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	rel, err := oxiCloudMutableWebDAVRel(a.str("path"))
	if err != nil {
		return nil, err
	}
	target := o.webdavRoot + "/" + oxiCloudQuote(rel, "/") + "/"
	resp, err := o.request(ctx, username, password, http.MethodDelete, target, nil, nil, nil, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "delete folder", 200, 204, 207); err != nil {
		return nil, err
	}
	if resp.StatusCode == 207 {
		if err := oxiCloudCheckMultistatus(resp, "delete folder"); err != nil {
			return nil, err
		}
	}
	return FormatJSON(map[string]any{"deleted": true, "path": "/" + rel}, o.maxChars), nil
}

func (o *oxiCloudAdapter) moveOrCopy(ctx context.Context, username, password string, a *oxiCloudArgs, method string) (any, error) {
	sourceRel, err := oxiCloudMutableWebDAVRel(a.str("source_path"))
	if err != nil {
		return nil, err
	}
	destinationRel, err := oxiCloudMutableWebDAVRel(a.str("destination_path"))
	if err != nil {
		return nil, err
	}
	if err := oxiCloudGuardMoveCopy(sourceRel, destinationRel); err != nil {
		return nil, err
	}
	source := o.webdavRoot + "/" + oxiCloudQuote(sourceRel, "/")
	destination := o.webdavRoot + "/" + oxiCloudQuote(destinationRel, "/")
	destinationURL, err := oxiCloudDAVAbsoluteURL(o.baseURL, destination)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckDestination(destinationURL, o.baseURL, o.webdavRoot); err != nil {
		return nil, err
	}
	overwrite := a.boolv("overwrite", false)
	headers := http.Header{
		"Destination": {destinationURL},
		"Overwrite":   {"F"},
	}
	if overwrite {
		headers.Set("Overwrite", "T")
	}
	if method == http.MethodPost {
		method = "COPY"
	}
	if method == "COPY" {
		headers.Set("Depth", "infinity")
	}
	resp, err := o.request(ctx, username, password, method, source, nil, headers, nil, false)
	if err != nil {
		return nil, err
	}
	action := "move file or folder"
	successKey := "moved"
	if method == "COPY" {
		action = "copy file or folder"
		successKey = "copied"
	}
	if err := oxiCloudCheckWriteResponse(resp, action, 201, 204); err != nil {
		return nil, err
	}
	etag, err := oxiCloudETagValue(resp.Header.Get("ETag"))
	if err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{
		successKey:         true,
		"source_path":      "/" + sourceRel,
		"destination_path": "/" + destinationRel,
		"overwritten":      overwrite && resp.StatusCode == 204,
		"etag":             oxiCloudNilIfEmpty(etag),
	}, o.maxChars), nil
}

// ---------------------------------------------------------------------------
// Share links (REST /api/shares)
// ---------------------------------------------------------------------------

var oxiCloudShareItemTypes = map[string]bool{"file": true, "folder": true}

func (o *oxiCloudAdapter) sharesList(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	pageLimit := oxiCloudMaxInt(1, oxiCloudMinInt(a.intv("limit", 25), 100))
	pageNo := oxiCloudMaxInt(1, a.intv("page", 1))
	params := url.Values{}
	itemFilter := strings.TrimSpace(a.str("item_id")) != ""
	if itemFilter {
		kind := strings.ToLower(strings.TrimSpace(a.str("item_type")))
		if !oxiCloudShareItemTypes[kind] {
			return nil, NewValueError("item_type must be 'file' or 'folder' when item_id is given.")
		}
		itemID, err := oxiCloudSingleLine(a.str("item_id"), "item_id", 128, true)
		if err != nil {
			return nil, err
		}
		params.Set("item_id", itemID)
		params.Set("item_type", kind)
	} else {
		params.Set("page", strconv.Itoa(pageNo))
		params.Set("per_page", strconv.Itoa(pageLimit+1))
	}
	resp, err := o.request(ctx, username, password, http.MethodGet, "/api/shares", params, nil, nil, false)
	if err != nil {
		return nil, err
	}
	if err := resp.EnsureSuccess(); err != nil {
		return nil, err
	}
	payload, err := resp.JSON()
	if err != nil {
		return nil, err
	}
	array, ok := ArrayValue(payload)
	if !ok {
		return nil, NewValueError("upstream returned an unexpected shares response shape")
	}
	rows := []map[string]any{}
	for _, item := range array {
		if object, ok := ObjectValue(item); ok {
			rows = append(rows, object)
		}
	}
	pageRows := rows
	hasMore := false
	if !itemFilter {
		pageRows = rows
		if len(pageRows) > pageLimit {
			pageRows = pageRows[:pageLimit]
		}
		hasMore = len(rows) > pageLimit
	}
	shares := []any{}
	for _, row := range pageRows {
		shares = append(shares, map[string]any{
			"id":             row["id"],
			"item_id":        row["item_id"],
			"item_name":      row["item_name"],
			"item_type":      row["item_type"],
			"token":          row["token"],
			"url":            row["url"],
			"has_password":   row["has_password"],
			"expires_at":     row["expires_at"],
			"created_at":     row["created_at"],
			"created_by":     row["created_by"],
			"access_count":   row["access_count"],
			"max_downloads":  row["max_downloads"],
			"download_count": row["download_count"],
		})
	}
	var nextPage any
	if hasMore {
		nextPage = pageNo + 1
	}
	return FormatJSON(map[string]any{
		"item_id":   oxiCloudNilIfEmpty(strings.TrimSpace(a.str("item_id"))),
		"count":     len(shares),
		"limit":     pageLimit,
		"page":      pageNo,
		"has_more":  hasMore,
		"next_page": nextPage,
		"shares":    shares,
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) shareCreate(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	body := map[string]any{}
	validationErr := func() error {
		itemID, err := oxiCloudSingleLine(a.str("item_id"), "item_id", 128, true)
		if err != nil {
			return err
		}
		itemType, err := oxiCloudSingleLine(a.str("item_type"), "item_type", 16, true)
		if err != nil {
			return err
		}
		itemType = strings.ToLower(itemType)
		if !oxiCloudShareItemTypes[itemType] {
			return NewValueError("item_type must be 'file' or 'folder'.")
		}
		body["item_id"] = itemID
		body["item_type"] = itemType
		if name, err := oxiCloudSingleLine(a.str("item_name"), "item_name", 512, false); err != nil {
			return err
		} else if name != "" {
			body["item_name"] = name
		}
		if sharePassword, err := oxiCloudSingleLine(a.str("password"), "password", 256, false); err != nil {
			return err
		} else if sharePassword != "" {
			body["password"] = sharePassword
		}
		expires, err := oxiCloudSingleLine(a.str("expires_at"), "expires_at", 64, false)
		if err != nil {
			return err
		}
		if expires != "" {
			if oxiCloudEpochSecondsRE.MatchString(expires) {
				if number, err := strconv.ParseInt(expires, 10, 64); err == nil {
					body["expires_at"] = number
				} else {
					trimmed := strings.TrimLeft(expires, "0")
					if trimmed == "" {
						body["expires_at"] = int64(0)
					} else {
						body["expires_at"] = json.Number(trimmed)
					}
				}
			} else {
				if _, ok := oxiCloudParseISODateTime(strings.ReplaceAll(expires, "Z", "+00:00")); !ok {
					return NewValueError("expires_at must be epoch seconds or an ISO-8601/RFC 3339 datetime.")
				}
				body["expires_at"] = expires
			}
		}
		maxDownloads := a.intv("max_downloads", 0)
		if maxDownloads < 0 {
			return NewValueError("max_downloads must be a non-negative integer (0 = unlimited).")
		}
		if maxDownloads > 0 {
			body["max_downloads"] = maxDownloads
		}
		return nil
	}()
	if validationErr != nil {
		return fmt.Sprintf("Error creating OxiCloud share: %s", validationErr.Error()), nil
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	headers := http.Header{"Content-Type": {"application/json"}}
	resp, err := o.request(ctx, username, password, http.MethodPost, "/api/shares", nil, headers, encoded, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "create share", 200, 201); err != nil {
		return nil, err
	}
	share, err := resp.JSON()
	if err != nil {
		return nil, err
	}
	var id any
	var shareURL any
	if object, ok := ObjectValue(share); ok {
		id = object["id"]
		shareURL = object["url"]
	}
	return FormatJSON(map[string]any{
		"created": true,
		"id":      id,
		"url":     shareURL,
		"share":   share,
	}, o.maxChars), nil
}

func oxiCloudIsUUID(value string) bool {
	trimmed := strings.TrimSpace(value)
	lowered := strings.ToLower(trimmed)
	if strings.HasPrefix(lowered, "urn:uuid:") {
		trimmed = trimmed[len("urn:uuid:"):]
	}
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	return oxiCloudUUIDPlainRE.MatchString(trimmed) || oxiCloudUUIDDashedRE.MatchString(trimmed)
}

func (o *oxiCloudAdapter) shareDelete(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	share, err := oxiCloudSingleLine(a.str("share_id"), "share_id", 64, true)
	if err != nil {
		return "Error deleting OxiCloud share: " + err.Error(), nil
	}
	if !oxiCloudIsUUID(share) {
		return "Error deleting OxiCloud share: share_id must be a share UUID.", nil
	}
	resp, err := o.request(ctx, username, password, http.MethodDelete, "/api/shares/"+oxiCloudQuote(share, ""), nil, nil, nil, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "delete share", 200, 204); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"deleted": true, "id": share}, o.maxChars), nil
}

// ---------------------------------------------------------------------------
// Trash (REST /api/trash)
// ---------------------------------------------------------------------------

func (o *oxiCloudAdapter) trashItemsList(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	pageLimit := oxiCloudMaxInt(1, oxiCloudMinInt(a.intv("limit", 50), 200))
	params := url.Values{}
	params.Set("limit", strconv.Itoa(pageLimit))
	cursor, err := oxiCloudSingleLine(a.str("cursor"), "cursor", 512, false)
	if err != nil {
		return nil, err
	}
	if cursor != "" {
		params.Set("cursor", cursor)
	}
	orderBy, err := oxiCloudSingleLine(a.str("order_by"), "order_by", 32, false)
	if err != nil {
		return nil, err
	}
	if orderBy != "" {
		switch orderBy {
		case "expires_at", "trashed_at", "name", "type", "size":
		default:
			return nil, NewValueError("order_by must be one of: expires_at, trashed_at, name, type, size.")
		}
		params.Set("order_by", orderBy)
	}
	resourceTypes, err := oxiCloudSingleLine(a.str("resource_types"), "resource_types", 64, false)
	if err != nil {
		return nil, err
	}
	if resourceTypes != "" {
		kinds := []string{}
		valid := true
		for _, part := range strings.Split(resourceTypes, ",") {
			kind := strings.ToLower(strings.TrimSpace(part))
			if kind == "" {
				continue
			}
			if !oxiCloudShareItemTypes[kind] {
				valid = false
				break
			}
			kinds = append(kinds, kind)
		}
		if !valid || len(kinds) == 0 {
			return nil, NewValueError("resource_types must be 'file', 'folder' or 'file,folder'.")
		}
		params.Set("resource_types", strings.Join(kinds, ","))
	}
	if a.boolv("reverse", false) {
		params.Set("reverse", "true")
	}
	resp, err := o.request(ctx, username, password, http.MethodGet, "/api/trash/resources", params, nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := resp.EnsureSuccess(); err != nil {
		return nil, err
	}
	payload, err := resp.JSON()
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(payload)
	if !ok {
		return nil, NewValueError("upstream returned an unexpected trash response shape")
	}
	itemsArray, ok := ArrayValue(object["items"])
	if !ok {
		return nil, NewValueError("upstream returned an unexpected trash response shape")
	}
	items := []any{}
	for _, item := range itemsArray {
		if _, ok := ObjectValue(item); ok {
			items = append(items, item)
		}
	}
	nextCursor := object["next_cursor"]
	var nextValue any
	if text, ok := ValueString(nextCursor); ok && text != "" {
		nextValue = text
	}
	return FormatJSON(map[string]any{
		"count":       len(items),
		"limit":       pageLimit,
		"cursor":      oxiCloudNilIfEmpty(cursor),
		"next_cursor": nextValue,
		"has_more":    Truthy(nextCursor),
		"items":       items,
	}, o.maxChars), nil
}

func (o *oxiCloudAdapter) trashItemRestore(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	trash, err := oxiCloudSingleLine(a.str("trash_id"), "trash_id", 64, true)
	if err != nil {
		return "Error restoring OxiCloud trash item: " + err.Error(), nil
	}
	if !oxiCloudIsUUID(trash) {
		return "Error restoring OxiCloud trash item: trash_id must be a trashed item UUID.", nil
	}
	resp, err := o.request(ctx, username, password, http.MethodPost, "/api/trash/"+oxiCloudQuote(trash, "")+"/restore", nil, nil, nil, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "restore trash item", 200); err != nil {
		return nil, err
	}
	result := map[string]any{}
	if len(resp.Body) > 0 {
		decoded, err := resp.JSON()
		if err != nil {
			return nil, err
		}
		if object, ok := ObjectValue(decoded); ok {
			result = object
		}
	}
	return FormatJSON(map[string]any{"restored": true, "id": trash, "result": result}, o.maxChars), nil
}

func (o *oxiCloudAdapter) trashEmpty(ctx context.Context, username, password string) (any, error) {
	resp, err := o.request(ctx, username, password, http.MethodDelete, "/api/trash/empty", nil, nil, nil, false)
	if err != nil {
		return nil, err
	}
	if err := oxiCloudCheckWriteResponse(resp, "empty trash", 200, 204); err != nil {
		return nil, err
	}
	result := map[string]any{}
	if len(resp.Body) > 0 {
		decoded, err := resp.JSON()
		if err != nil {
			return nil, err
		}
		if object, ok := ObjectValue(decoded); ok {
			result = object
		}
	}
	return FormatJSON(map[string]any{"emptied": true, "result": result}, o.maxChars), nil
}

// ---------------------------------------------------------------------------
// Raw-byte transfer discovery (file_transfer.py)
// ---------------------------------------------------------------------------

func (o *oxiCloudAdapter) transferInfo(ctx context.Context, username, password string, a *oxiCloudArgs) (any, error) {
	rel, err := oxiCloudStrictRelPath(a.str("path"))
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"path":           "/" + rel,
		"endpoint":       "/mcp/pim/files/" + oxiCloudQuote(rel, "/"),
		"authentication": "same Bearer key and identity as this MCP connection",
		"openwebui_companion": map[string]any{
			"toolkit":  "homelab_file_transfer",
			"upload":   "upload_attachment_to_oxicloud",
			"download": "download_oxicloud_file",
		},
		"agent_client": "ilnmors-mcp-file --url <MCP-origin> upload <local-file> <remote-path>, or download <remote-path> <local-file>",
		"download": map[string]any{
			"method":           "GET",
			"optional_headers": []string{"Range", "If-Match"},
		},
		"upload": map[string]any{
			"method":             "PUT",
			"body":               "raw bytes",
			"content_type":       "file MIME type",
			"required_condition": "If-None-Match: * to create, or current If-Match ETag to replace",
		},
		"max_upload_bytes": TransferMaxBytes(o.cfg, "oxicloud", oxiCloudTransferDefaultMax),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return string(encoded), nil
}
