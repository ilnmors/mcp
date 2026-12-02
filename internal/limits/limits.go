// Package limits implements output size guards, safe text checks, and
// secret-redacting error formatting compatible with ilnmors_mcp.limits.
package limits

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DefaultMaxChars is the default model-facing output budget.
const DefaultMaxChars = 6000

// TEXTExtensions lists file extensions treated as safe text.
var TEXTExtensions = map[string]struct{}{
	".txt": {}, ".md": {}, ".markdown": {}, ".rst": {}, ".csv": {}, ".tsv": {},
	".json": {}, ".yaml": {}, ".yml": {}, ".toml": {}, ".ini": {}, ".cfg": {},
	".conf": {}, ".log": {}, ".xml": {}, ".html": {}, ".htm": {}, ".ics": {},
	".vcf": {}, ".py": {}, ".sh": {}, ".sql": {}, ".tex": {}, ".org": {},
}

// TEXTMIMEPrefixes lists MIME prefixes treated as safe text.
var TEXTMIMEPrefixes = []string{"text/"}

// TEXTMIMEExact lists exact MIME types treated as safe text.
var TEXTMIMEExact = map[string]struct{}{
	"application/json":       {},
	"application/xml":        {},
	"application/yaml":       {},
	"application/x-yaml":     {},
	"application/toml":       {},
	"application/csv":        {},
	"application/javascript": {},
}

var (
	authHeaderPattern = regexp.MustCompile(`(?i)(authorization:\s*(bearer|basic|token)\s+)[^\s"']+`)
	keyValuePattern   = regexp.MustCompile(`(?i)(password|passwd|token|api[_-]?key|secret)=([^\s&;"']+)`)
	dsnPattern        = regexp.MustCompile(`(?i)(postgres(ql)?://[^:/\s]+:)[^@\s]+(@)`)
	httpStatusPattern = regexp.MustCompile(`\b([45][0-9][0-9])\b`)
	httpHintPattern   = regexp.MustCompile(`\bHTTP\s+[45][0-9][0-9]`)
)

var protectedKeys = map[string]struct{}{
	"id": {}, "uid": {}, "url": {}, "href": {}, "path": {}, "resource_path": {},
	"etag": {}, "cursor": {}, "next_cursor": {}, "next_offset": {}, "offset": {},
	"page": {}, "limit": {}, "total": {}, "count": {}, "has_more": {}, "next": {},
	"pagination": {}, "base64": {}, "content_base64": {}, "data_base64": {},
	"inputSchema": {}, "outputSchema": {},
}

var httpErrorCodes = map[string]string{
	"401": "upstream_unauthorized",
	"403": "upstream_forbidden",
	"404": "not_found",
	"409": "conflict",
	"412": "precondition_failed",
	"429": "rate_limited",
}

var nextActions = map[string]string{
	"upstream_unauthorized": "Stop. Fix the service credential before retrying.",
	"upstream_forbidden":    "Stop. The service denied this operation; do not try other tools to bypass it.",
	"forbidden":             "Stop. This key lacks permission; do not retry or switch tools to bypass it.",
	"missing_credentials":   "Stop. Configure this user's service credential first.",
	"not_found":             "Refresh the resource list once and use an exact returned ID/path; if absent, stop and report not found.",
	"conflict":              "Inspect the existing resource and report the conflict; do not repeat the same write.",
	"precondition_failed":   "Refresh the resource and ETag; do not overwrite a concurrent change without user intent.",
	"upstream_timeout":      "Do not loop. Verify whether a write succeeded before any retry; otherwise report the timeout.",
	"rate_limited":          "Stop this loop and report rate limiting; retry only after backoff.",
	"output_limit":          "Retry the same page once with a smaller limit; preserve its cursor. If still too large, stop.",
}

const defaultNextAction = "Inspect the exact tool schema and correct invalid arguments once. Never repeat an unchanged failure; verify state before retrying an uncertain write. If still failing, stop and report the error."

const terminalNextAction = "STOP TOOL USE for this task. Return a final answer explaining the credential/permission blocker. Do not search, retry, inspect files/chats or call health tools."

// TruncateText bounds text to maxChars runes and appends a truncation marker.
// A non-positive maxChars disables truncation.
func TruncateText(text string, maxChars ...int) string {
	limit := DefaultMaxChars
	if len(maxChars) > 0 {
		limit = maxChars[0]
	}
	length := runeLen(text)
	if limit <= 0 || length <= limit {
		return text
	}
	keep := limit - 64
	if keep < 0 {
		keep = 0
	}
	kept := strings.TrimRightFunc(prefixRunes(text, keep), unicode.IsSpace)
	return fmt.Sprintf("%s\n\n[truncated: %d chars total, limit %d]", kept, length, limit)
}

// FormatJSON bounds structured output without ever slicing through JSON
// syntax. It compacts whitespace and shortens descriptive strings before
// falling back to an explicit output_limit error.
func FormatJSON(data any, maxChars ...int) string {
	limit := DefaultMaxChars
	if len(maxChars) > 0 {
		limit = maxChars[0]
	}
	payload := normalizeJSON(data)
	pretty := prettyJSON(payload)
	if limit <= 0 || runeLen(pretty) <= limit {
		return pretty
	}
	if compact := compactJSON(payload); runeLen(compact) <= limit {
		return compact
	}

	root, ok := payload.(map[string]any)
	if !ok {
		root = map[string]any{"data": payload}
		payload = root
	}
	meta, ok := root["_mcp_meta"].(map[string]any)
	if !ok {
		meta = map[string]any{}
		root["_mcp_meta"] = meta
	}
	meta["truncated"] = true
	meta["original_chars"] = runeLen(pretty)

	for _, cap := range []int{2048, 1024, 512, 256, 128, 64, 32} {
		shorten(payload, cap)
		if rendered := compactJSON(payload); runeLen(rendered) <= limit {
			return rendered
		}
	}

	// Never drop rows while retaining the backend's next cursor: that silently
	// skips resources. Binary chunks likewise must stay byte-for-byte intact.
	var fallback map[string]any
	if hasAnyKey(root, "base64", "content_base64", "data_base64") {
		fallback = map[string]any{
			"ok":        false,
			"error":     "output_limit",
			"detail":    "Error: request a smaller binary chunk.",
			"_mcp_meta": map[string]any{"truncated": true},
		}
	} else {
		fallback = map[string]any{
			"ok":        false,
			"error":     "output_limit",
			"detail":    "Error: retry this page with a smaller limit; do not advance its cursor.",
			"_mcp_meta": map[string]any{"truncated": true, "retry_same_page": true},
		}
	}
	rendered := compactJSON(fallback)
	if runeLen(rendered) <= limit {
		return rendered
	}
	if limit >= 18 {
		return `{"truncated":true}`
	}
	return "null"
}

// NormalizeToolOutput wraps a tool result in the common JSON envelope while
// retaining successful top-level fields. The boolean reports failure.
func NormalizeToolOutput(value string, maxChars int, arguments map[string]any) (string, bool) {
	text := strings.TrimSpace(value)
	failed := strings.HasPrefix(text, "Error") ||
		strings.HasPrefix(text, "Refused") ||
		strings.HasPrefix(text, "PermissionDenied")

	var result map[string]any
	if failed {
		status, hasStatus := detectHTTPStatus(text)
		code := "tool_error"
		detail := text
		if hasStatus {
			if mapped, ok := httpErrorCodes[strconv.Itoa(status)]; ok {
				code = mapped
			} else {
				code = "upstream_error"
			}
			if strings.Contains(text, "HTTPStatusError") {
				detail = fmt.Sprintf("Error: upstream service returned HTTP %d.", status)
			}
		}
		if strings.Contains(text, "Timeout") || strings.Contains(strings.ToLower(text), "timed out") {
			code = "upstream_timeout"
			detail = "Error: upstream service timed out."
		}
		if strings.Contains(text, "PermissionDeniedError") || strings.Contains(text, "scopes do not permit") {
			code = "forbidden"
		} else if strings.Contains(text, "not configured for user") {
			code = "missing_credentials"
		}
		result = map[string]any{
			"ok":     false,
			"error":  code,
			"detail": TruncateText(detail, 500),
		}
		if hasStatus {
			result["status"] = status
		}
	} else {
		var parsed any
		if err := json.Unmarshal([]byte(text), &parsed); err != nil {
			parsed = map[string]any{"detail": value}
		}
		if parsedMap, ok := parsed.(map[string]any); ok {
			result = parsedMap
		} else {
			result = map[string]any{"data": parsed}
		}
		if _, ok := result["ok"]; !ok {
			result["ok"] = !truthy(result["error"])
		}
		failed = isFalse(result["ok"])
		if isZeroCount(result["count"]) {
			if _, exists := result["_mcp_meta"]; !exists {
				meta := map[string]any{}
				result["_mcp_meta"] = meta
				meta["empty"] = true
				meta["filters_supplied"] = filtersSupplied(arguments)
			} else if meta, ok := result["_mcp_meta"].(map[string]any); ok {
				meta["empty"] = true
				meta["filters_supplied"] = filtersSupplied(arguments)
			}
		}
		if meta, ok := result["_mcp_meta"].(map[string]any); ok && truthy(meta["rows_omitted"]) && len(arguments) > 0 {
			meta["retry_same_page"] = true
		}
	}

	if failed {
		errorName := stringValue(result["error"])
		terminal := isTerminalError(errorName)
		if existing, ok := result["terminal"]; ok && isTrue(existing) {
			terminal = true
		}
		result["terminal"] = terminal
		if _, ok := result["next_action"]; !ok {
			if action, found := nextActions[errorName]; found {
				result["next_action"] = action
			} else {
				result["next_action"] = defaultNextAction
			}
		}
		if _, ok := result["repeat_unchanged"]; !ok {
			result["repeat_unchanged"] = false
		}
		if terminal {
			result["next_action"] = terminalNextAction
		}
	}

	rendered := FormatJSON(result, maxChars)
	var final any
	if err := json.Unmarshal([]byte(rendered), &final); err == nil {
		if finalMap, ok := final.(map[string]any); ok && isFalse(finalMap["ok"]) {
			failed = true
		}
	}
	return rendered, failed
}

// IsAllowedTextFile reports whether content_type or the path extension marks a
// file as safe to return as text.
func IsAllowedTextFile(path string, contentType string) bool {
	if contentType != "" {
		mime := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
		for _, prefix := range TEXTMIMEPrefixes {
			if strings.HasPrefix(mime, prefix) {
				return true
			}
		}
		if _, ok := TEXTMIMEExact[mime]; ok {
			return true
		}
		if mime != "" && mime != "application/octet-stream" {
			return false
		}
	}
	lower := strings.ToLower(path)
	for ext := range TEXTExtensions {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// SanitizeError renders an error and redacts known secrets, authorization
// headers, credential query parameters, and PostgreSQL DSN passwords.
func SanitizeError(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	msg := errorTypeName(err) + ": " + err.Error()
	for _, secret := range secrets {
		if runeLen(secret) >= 4 {
			msg = strings.ReplaceAll(msg, secret, "[REDACTED]")
		}
	}
	msg = authHeaderPattern.ReplaceAllString(msg, "${1}[REDACTED]")
	msg = keyValuePattern.ReplaceAllString(msg, "${1}=[REDACTED]")
	msg = dsnPattern.ReplaceAllString(msg, "${1}=[REDACTED]")
	return TruncateText(msg, 800)
}

func detectHTTPStatus(text string) (int, bool) {
	if !strings.Contains(text, "HTTPStatusError") && !httpHintPattern.MatchString(text) {
		return 0, false
	}
	match := httpStatusPattern.FindStringSubmatch(text)
	if match == nil {
		return 0, false
	}
	status, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, false
	}
	return status, true
}

func filtersSupplied(arguments map[string]any) bool {
	if len(arguments) == 0 {
		return false
	}
	for _, key := range []string{
		"query", "search", "status", "tag", "category", "collection_id",
		"project_id", "host", "unit",
	} {
		value, ok := arguments[key]
		if !ok {
			continue
		}
		switch typed := value.(type) {
		case nil:
		case string:
			if typed != "" {
				return true
			}
		default:
			rv := reflect.ValueOf(value)
			switch rv.Kind() {
			case reflect.Slice, reflect.Map, reflect.Array:
				if rv.Len() > 0 {
					return true
				}
			default:
				return true
			}
		}
	}
	return false
}

func isZeroCount(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return !typed
	case int:
		return typed == 0
	case int64:
		return typed == 0
	case float64:
		return typed == 0
	case json.Number:
		number, err := typed.Float64()
		return err == nil && number == 0
	default:
		return false
	}
}

func isTerminalError(name string) bool {
	switch name {
	case "upstream_unauthorized", "upstream_forbidden", "forbidden", "missing_credentials":
		return true
	}
	return false
}

func stringValue(value any) string {
	if value == nil {
		return "None"
	}
	if text, ok := value.(string); ok {
		return text
	}
	return fmt.Sprint(value)
}

func isFalse(value any) bool {
	flag, ok := value.(bool)
	return ok && !flag
}

func isTrue(value any) bool {
	flag, ok := value.(bool)
	return ok && flag
}

func truthy(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return typed != ""
	case int:
		return typed != 0
	case int64:
		return typed != 0
	case float64:
		return typed != 0
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Slice, reflect.Map, reflect.Array:
		return rv.Len() > 0
	}
	return true
}

func hasAnyKey(mapping map[string]any, keys ...string) bool {
	for _, key := range keys {
		if _, ok := mapping[key]; ok {
			return true
		}
	}
	return false
}

func shorten(value any, cap int) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if key == "_mcp_meta" {
				continue
			}
			if _, protected := protectedKeys[key]; protected {
				continue
			}
			if text, ok := child.(string); ok && runeLen(text) > cap {
				keep := cap - 14
				if keep < 0 {
					keep = 0
				}
				typed[key] = prefixRunes(text, keep) + " [shortened]"
			} else {
				shorten(child, cap)
			}
		}
	case []any:
		for _, child := range typed {
			shorten(child, cap)
		}
	}
}

func runeLen(text string) int {
	return utf8.RuneCountInString(text)
}

func prefixRunes(text string, count int) string {
	if count <= 0 {
		return ""
	}
	runes := []rune(text)
	if count >= len(runes) {
		return text
	}
	return string(runes[:count])
}

func compactJSON(value any) string {
	return encodeJSON(value, false)
}

func prettyJSON(value any) string {
	return encodeJSON(value, true)
}

func encodeJSON(value any, indent bool) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if indent {
		encoder.SetIndent("", "  ")
	}
	if err := encoder.Encode(value); err != nil {
		return "null"
	}
	return strings.TrimSuffix(buffer.String(), "\n")
}

// normalizeJSON mirrors json.loads(json.dumps(value, ensure_ascii=False,
// default=str)): JSON-compatible values are preserved and anything else is
// coerced to a string (or a marshalled object) instead of failing.
func normalizeJSON(value any) any {
	switch typed := value.(type) {
	case nil:
		return nil
	case bool, string, json.Number:
		return typed
	case int, int8, int16, int32, int64:
		return typed
	case uint, uint8, uint16, uint32, uint64:
		return typed
	case float32:
		return finiteFloat(float64(typed))
	case float64:
		return finiteFloat(typed)
	case []byte:
		return base64.StdEncoding.EncodeToString(typed)
	case []any:
		result := make([]any, len(typed))
		for i, item := range typed {
			result[i] = normalizeJSON(item)
		}
		return result
	case map[string]any:
		result := make(map[string]any, len(typed))
		for key, item := range typed {
			result[key] = normalizeJSON(item)
		}
		return result
	}

	rv := reflect.ValueOf(value)
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Bool:
		return rv.Bool()
	case reflect.String:
		return rv.String()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint()
	case reflect.Float32, reflect.Float64:
		return finiteFloat(rv.Float())
	case reflect.Slice, reflect.Array:
		result := make([]any, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			result[i] = normalizeJSON(rv.Index(i).Interface())
		}
		return result
	case reflect.Map:
		result := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			key := iter.Key()
			var text string
			if key.Kind() == reflect.String {
				text = key.String()
			} else {
				text = jsonKeyString(key.Interface())
			}
			result[text] = normalizeJSON(iter.Value().Interface())
		}
		return result
	case reflect.Struct:
		encoded, err := json.Marshal(rv.Interface())
		if err != nil {
			return fmt.Sprint(value)
		}
		var decoded any
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			return fmt.Sprint(value)
		}
		return decoded
	default:
		return fmt.Sprint(value)
	}
}

func jsonKeyString(value any) string {
	switch typed := value.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(typed)
	case string:
		return typed
	default:
		return fmt.Sprint(value)
	}
}

func finiteFloat(value float64) any {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Sprint(value)
	}
	return value
}

func errorTypeName(err error) string {
	name := reflect.TypeOf(err).String()
	name = strings.TrimPrefix(name, "*")
	if index := strings.LastIndex(name, "."); index >= 0 {
		name = name[index+1:]
	}
	switch name {
	case "", "errorString", "wrapError", "fundamental", "joinError":
		return "Error"
	}
	return name
}
