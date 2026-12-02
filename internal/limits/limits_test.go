package limits

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

type sampleError struct{}

func (sampleError) Error() string { return "sample failure" }

func decodeObject(t *testing.T, rendered string) map[string]any {
	t.Helper()
	if !json.Valid([]byte(rendered)) {
		t.Fatalf("output is not valid JSON: %s", rendered)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(rendered), &data); err != nil {
		t.Fatalf("unmarshal output: %v\n%s", err, rendered)
	}
	return data
}

func TestTruncateText(t *testing.T) {
	out := TruncateText(strings.Repeat("a", 500), 120)
	if runeLen(out) > 120 {
		t.Fatalf("truncated output exceeds limit: %d", runeLen(out))
	}
	if !strings.Contains(out, "[truncated: 500 chars total, limit 120]") {
		t.Fatalf("missing truncation marker: %q", out)
	}

	short := "short text"
	if got := TruncateText(short, 120); got != short {
		t.Fatalf("short text should be unchanged: %q", got)
	}
	if got := TruncateText(short, 0); got != short {
		t.Fatalf("non-positive limit should disable truncation: %q", got)
	}

	// Limits count characters, not bytes, for multi-byte text.
	korean := strings.Repeat("가", 500)
	out = TruncateText(korean, 120)
	if runeLen(out) > 120 {
		t.Fatalf("rune budget exceeded: %d", runeLen(out))
	}
	if !strings.Contains(out, "[truncated: 500 chars total, limit 120]") {
		t.Fatalf("missing marker for Korean text: %q", out)
	}

	// Trailing whitespace at the cut point is stripped before the marker.
	out = TruncateText(strings.Repeat("a", 55)+"    "+strings.Repeat("b", 100), 120)
	if strings.Contains(out, "    \n\n[truncated") {
		t.Fatalf("trailing whitespace was not stripped: %q", out)
	}
}

func TestFormatJSONLargeBookmarkPageKeepsIDsAndCursor(t *testing.T) {
	rows := make([]any, 0, 30)
	for i := 300; i < 330; i++ {
		rows = append(rows, map[string]any{
			"id":          i,
			"title":       "Episode " + strconv.Itoa(i),
			"description": strings.Repeat("설명", 2000),
			"url":         "https://example.test/episode/" + strconv.Itoa(i),
		})
	}
	input := map[string]any{"count": 30, "results": rows, "next_offset": 30}
	rendered := FormatJSON(input, 6000)
	if runeLen(rendered) > 6000 {
		t.Fatalf("output exceeds 6000 chars: %d", runeLen(rendered))
	}
	data := decodeObject(t, rendered)
	results, ok := data["results"].([]any)
	if !ok || len(results) != 30 {
		t.Fatalf("rows were dropped: %#v", data["results"])
	}
	for index, item := range results {
		row := item.(map[string]any)
		if int(row["id"].(float64)) != 300+index {
			t.Fatalf("row %d id = %v", index, row["id"])
		}
	}
	if data["next_offset"].(float64) != 30 {
		t.Fatalf("next_offset = %v", data["next_offset"])
	}
	if data["count"].(float64) != 30 {
		t.Fatalf("count = %v", data["count"])
	}
	meta := data["_mcp_meta"].(map[string]any)
	if meta["truncated"] != true {
		t.Fatalf("truncated meta = %#v", meta)
	}
}

func TestFormatJSONOversizePageFailsExplicitly(t *testing.T) {
	rows := make([]any, 0, 40)
	for i := 0; i < 40; i++ {
		rows = append(rows, map[string]any{
			"id":    "id" + strings.Repeat(strconv.Itoa(i), 500),
			"title": "x",
		})
	}
	payload, err := json.Marshal(map[string]any{"results": rows, "next_cursor": "next"})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	rendered, failed := NormalizeToolOutput(string(payload), 6000, nil)
	if !failed {
		t.Fatal("oversize page should report an error")
	}
	data := decodeObject(t, rendered)
	if data["error"] != "output_limit" {
		t.Fatalf("error = %v", data["error"])
	}
	if _, ok := data["next_cursor"]; ok {
		t.Fatal("next_cursor must not survive an output_limit error")
	}
	meta := data["_mcp_meta"].(map[string]any)
	if meta["retry_same_page"] != true {
		t.Fatalf("retry_same_page = %v", meta)
	}
}

func TestFormatJSONBudgetsAlwaysReturnCompleteJSON(t *testing.T) {
	input := map[string]any{
		"rows":  []any{map[string]any{"id": strings.Repeat("x", 7000)}},
		"notes": strings.Repeat("한글", 9000),
	}
	for _, budget := range []int{4, 18, 80, 200, 6000} {
		rendered := FormatJSON(input, budget)
		if !json.Valid([]byte(rendered)) {
			t.Fatalf("budget %d produced invalid JSON: %s", budget, rendered)
		}
		if runeLen(rendered) > budget {
			t.Fatalf("budget %d exceeded: %d chars: %s", budget, runeLen(rendered), rendered)
		}
	}
}

func TestFormatJSONNonPositiveBudgetReturnsPretty(t *testing.T) {
	input := map[string]any{"rows": []any{map[string]any{"id": strings.Repeat("x", 7000)}}}
	rendered := FormatJSON(input, 0)
	if !strings.Contains(rendered, "\n  \"rows\": [") {
		t.Fatalf("expected pretty JSON: %q", rendered[:60])
	}
	if runeLen(rendered) <= 7000 {
		t.Fatalf("non-positive budget must not truncate: %d", runeLen(rendered))
	}
}

func TestFormatJSONBinaryChunkIsIntactOrExplicitError(t *testing.T) {
	raw := bytes.Repeat([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, 5120)
	encoded := base64.StdEncoding.EncodeToString(raw)
	rendered := FormatJSON(map[string]any{"base64": encoded, "next_offset": 5120}, 6000)
	data := decodeObject(t, rendered)
	if data["ok"] != false {
		t.Fatalf("ok = %v", data["ok"])
	}
	if data["error"] != "output_limit" {
		t.Fatalf("error = %v", data["error"])
	}
	if _, ok := data["base64"]; ok {
		t.Fatal("truncated base64 must not be returned")
	}
}

func TestNormalizeHTTPErrorContract(t *testing.T) {
	rendered, failed := NormalizeToolOutput(
		"Error updating item: RuntimeError: HTTP 409 conflict: duplicate external id", 6000, nil)
	if !failed {
		t.Fatal("expected failure")
	}
	data := decodeObject(t, rendered)
	if data["error"] != "conflict" || data["status"].(float64) != 409 {
		t.Fatalf("error contract = %#v", data)
	}
	if !strings.Contains(data["detail"].(string), "duplicate external id") {
		t.Fatalf("safe diagnostics were lost: %v", data["detail"])
	}

	rendered, failed = NormalizeToolOutput(
		"Error: HTTPStatusError: Client error '403 Forbidden' for url 'https://user:password@private/'", 6000, nil)
	if !failed {
		t.Fatal("expected failure")
	}
	data = decodeObject(t, rendered)
	if data["error"] != "upstream_forbidden" {
		t.Fatalf("error = %v", data["error"])
	}
	detail := data["detail"].(string)
	if strings.Contains(detail, "private") || strings.Contains(detail, "password") {
		t.Fatalf("raw httpx diagnostics leaked: %q", detail)
	}
	if data["terminal"] != true {
		t.Fatalf("forbidden errors should be terminal: %#v", data)
	}
	if !strings.HasPrefix(data["next_action"].(string), "STOP TOOL USE") {
		t.Fatalf("next_action = %v", data["next_action"])
	}
}

func TestNormalizeHTTPStatusCodes(t *testing.T) {
	cases := map[string]string{
		"401": "upstream_unauthorized",
		"403": "upstream_forbidden",
		"404": "not_found",
		"409": "conflict",
		"412": "precondition_failed",
		"429": "rate_limited",
		"500": "upstream_error",
	}
	for code, expected := range cases {
		rendered, failed := NormalizeToolOutput("Error: HTTP "+code+" upstream failure", 6000, nil)
		if !failed {
			t.Fatalf("HTTP %s should fail", code)
		}
		data := decodeObject(t, rendered)
		if data["error"] != expected {
			t.Fatalf("HTTP %s error = %v, want %s", code, data["error"], expected)
		}
		if data["status"] != any(float64(mustAtoi(t, code))) {
			t.Fatalf("HTTP %s status = %v", code, data["status"])
		}
	}
}

func TestNormalizeValidationNumbersAreNotHTTPStatus(t *testing.T) {
	rendered, failed := NormalizeToolOutput("Error: title must be at most 512 characters", 6000, nil)
	if !failed {
		t.Fatal("validation errors should fail")
	}
	data := decodeObject(t, rendered)
	if data["error"] != "tool_error" {
		t.Fatalf("error = %v", data["error"])
	}
	if _, ok := data["status"]; ok {
		t.Fatalf("validation numbers must not become status: %#v", data)
	}
	if data["terminal"] != false || data["repeat_unchanged"] != false {
		t.Fatalf("defaults = %#v", data)
	}
}

func TestNormalizeEmptyResultMetadata(t *testing.T) {
	rendered, failed := NormalizeToolOutput(`{"count": 0, "results": []}`, 6000, map[string]any{"query": "missing"})
	if failed {
		t.Fatal("empty result is success")
	}
	data := decodeObject(t, rendered)
	if data["ok"] != true {
		t.Fatalf("ok = %v", data["ok"])
	}
	meta := data["_mcp_meta"].(map[string]any)
	if len(meta) != 2 || meta["empty"] != true || meta["filters_supplied"] != true {
		t.Fatalf("meta = %#v", meta)
	}

	rendered, _ = NormalizeToolOutput(`{"count": 0, "results": []}`, 6000, nil)
	meta = decodeObject(t, rendered)["_mcp_meta"].(map[string]any)
	if meta["filters_supplied"] != false {
		t.Fatalf("no filters should be reported as false: %#v", meta)
	}

	rendered, _ = NormalizeToolOutput(`{"count": 0, "results": []}`, 6000, map[string]any{"query": "", "status": []any{}, "tag": nil, "limit": 0})
	meta = decodeObject(t, rendered)["_mcp_meta"].(map[string]any)
	if meta["filters_supplied"] != false {
		t.Fatalf("empty filters and an unlisted limit should be false: %#v", meta)
	}

	rendered, _ = NormalizeToolOutput(`{"count": 0, "results": []}`, 6000, map[string]any{"host": 0})
	meta = decodeObject(t, rendered)["_mcp_meta"].(map[string]any)
	if meta["filters_supplied"] != true {
		t.Fatalf("zero-valued host still counts as supplied: %#v", meta)
	}
}

func TestNormalizeTimeoutAndCredentialErrors(t *testing.T) {
	rendered, failed := NormalizeToolOutput("Error: upstream request timed out", 6000, nil)
	if !failed {
		t.Fatal("timeout should fail")
	}
	data := decodeObject(t, rendered)
	if data["error"] != "upstream_timeout" {
		t.Fatalf("timeout error = %v", data["error"])
	}
	if strings.Contains(data["next_action"].(string), "STOP TOOL USE") {
		t.Fatalf("timeouts are not terminal: %v", data["next_action"])
	}

	rendered, _ = NormalizeToolOutput("PermissionDeniedError: nope", 6000, nil)
	data = decodeObject(t, rendered)
	if data["error"] != "forbidden" || data["terminal"] != true {
		t.Fatalf("permission error = %#v", data)
	}
	if !strings.HasPrefix(data["next_action"].(string), "STOP TOOL USE") {
		t.Fatalf("next_action = %v", data["next_action"])
	}

	rendered, _ = NormalizeToolOutput("Error: service not configured for user", 6000, nil)
	data = decodeObject(t, rendered)
	if data["error"] != "missing_credentials" || data["terminal"] != true {
		t.Fatalf("missing credentials = %#v", data)
	}

	rendered, _ = NormalizeToolOutput("Refused: local policy", 6000, nil)
	data = decodeObject(t, rendered)
	if data["error"] != "tool_error" || data["terminal"] != false {
		t.Fatalf("refused error = %#v", data)
	}
	if data["next_action"] != defaultNextAction {
		t.Fatalf("next_action = %v", data["next_action"])
	}
}

func TestNormalizeNonJSONSuccess(t *testing.T) {
	rendered, failed := NormalizeToolOutput("  plain text result  ", 6000, nil)
	if failed {
		t.Fatal("plain text should be treated as success")
	}
	data := decodeObject(t, rendered)
	if data["ok"] != true {
		t.Fatalf("ok = %v", data["ok"])
	}
	if data["detail"] != "  plain text result  " {
		t.Fatalf("detail = %q", data["detail"])
	}

	rendered, failed = NormalizeToolOutput(`[1, 2, 3]`, 6000, nil)
	if failed {
		t.Fatal("JSON array should be success")
	}
	data = decodeObject(t, rendered)
	if data["ok"] != true {
		t.Fatalf("ok = %v", data["ok"])
	}
	if len(data["data"].([]any)) != 3 {
		t.Fatalf("data = %#v", data["data"])
	}
}

func TestNormalizeJSONErrorEnvelope(t *testing.T) {
	rendered, failed := NormalizeToolOutput(`{"error": "boom"}`, 6000, nil)
	if !failed {
		t.Fatal("error envelope should fail")
	}
	data := decodeObject(t, rendered)
	if data["ok"] != false || data["error"] != "boom" {
		t.Fatalf("error envelope = %#v", data)
	}
	if data["terminal"] != false || data["repeat_unchanged"] != false {
		t.Fatalf("error defaults = %#v", data)
	}
	if data["next_action"] != defaultNextAction {
		t.Fatalf("next_action = %v", data["next_action"])
	}

	// An explicit terminal flag survives.
	rendered, failed = NormalizeToolOutput(`{"error": "boom", "terminal": true}`, 6000, nil)
	if !failed {
		t.Fatal("expected failure")
	}
	data = decodeObject(t, rendered)
	if data["terminal"] != true || !strings.HasPrefix(data["next_action"].(string), "STOP TOOL USE") {
		t.Fatalf("explicit terminal = %#v", data)
	}
}

func TestNormalizeRowsOmittedRetriesSamePage(t *testing.T) {
	payload := `{"count": 5, "rows": [], "_mcp_meta": {"rows_omitted": 2}}`
	rendered, failed := NormalizeToolOutput(payload, 6000, map[string]any{"query": "x"})
	if failed {
		t.Fatal("rows_omitted alone should not fail")
	}
	meta := decodeObject(t, rendered)["_mcp_meta"].(map[string]any)
	if meta["retry_same_page"] != true {
		t.Fatalf("retry_same_page = %v", meta)
	}

	rendered, _ = NormalizeToolOutput(payload, 6000, nil)
	meta = decodeObject(t, rendered)["_mcp_meta"].(map[string]any)
	if _, ok := meta["retry_same_page"]; ok {
		t.Fatalf("no arguments should not request a retry: %#v", meta)
	}
}

func TestSanitizeErrorRedaction(t *testing.T) {
	if got := SanitizeError(nil, "secret"); got != "" {
		t.Fatalf("nil error should render empty, got %q", got)
	}
	err := errors.New("GET https://db?token=abc123 Authorization: Bearer mysecret postgres://u:pw99@infra/db")
	cleaned := SanitizeError(err, "mysecret")
	for _, leaked := range []string{"mysecret", "abc123", "pw99"} {
		if strings.Contains(cleaned, leaked) {
			t.Fatalf("%q leaked in %q", leaked, cleaned)
		}
	}
	if !strings.Contains(cleaned, "[REDACTED]") {
		t.Fatalf("expected redaction marker: %q", cleaned)
	}
	if !strings.HasPrefix(cleaned, "Error: ") {
		t.Fatalf("unexpected prefix: %q", cleaned)
	}

	cleaned = SanitizeError(sampleError{})
	if !strings.HasPrefix(cleaned, "sampleError: sample failure") {
		t.Fatalf("custom error type name = %q", cleaned)
	}

	// Secrets shorter than four characters are not masked by the list.
	cleaned = SanitizeError(errors.New("value abc here"), "abc")
	if !strings.Contains(cleaned, "abc") {
		t.Fatalf("short secret should not be masked: %q", cleaned)
	}

	// Key/value credentials and DSN passwords are redacted without an explicit list.
	cleaned = SanitizeError(errors.New("api_key=topsecret&password=hunter2 secret=abcdef"))
	for _, leaked := range []string{"topsecret", "hunter2", "abcdef"} {
		if strings.Contains(cleaned, leaked) {
			t.Fatalf("%q leaked in %q", leaked, cleaned)
		}
	}
}

func TestSanitizeErrorTruncates(t *testing.T) {
	cleaned := SanitizeError(errors.New(strings.Repeat("x", 2000)))
	if runeLen(cleaned) > 800 {
		t.Fatalf("sanitized error exceeds 800 chars: %d", runeLen(cleaned))
	}
	if !strings.Contains(cleaned, "[truncated:") {
		t.Fatalf("missing truncation marker: %q", cleaned[:80])
	}
}

func TestIsAllowedTextFile(t *testing.T) {
	cases := []struct {
		path        string
		contentType string
		allowed     bool
	}{
		{"notes/todo.md", "", true},
		{"data/export.json", "application/json; charset=utf-8", true},
		{"photos/vacation.jpg", "", false},
		{"archive.zip", "application/zip", false},
		{"notes/trick.md", "application/pdf", false},
		{"no-extension", "text/plain; charset=utf-8", true},
		{"blob.bin", "application/octet-stream", false},
		{"file.txt", "application/octet-stream", true},
		{"FILE.TXT", "", true},
		{"page.html", "text/html", true},
		{"data.yaml", "application/yaml", true},
		{"script.js", "application/javascript", true},
	}
	for _, tc := range cases {
		if got := IsAllowedTextFile(tc.path, tc.contentType); got != tc.allowed {
			t.Fatalf("IsAllowedTextFile(%q, %q) = %v, want %v", tc.path, tc.contentType, got, tc.allowed)
		}
	}
}

func TestFormatJSONNormalizesUnsupportedValues(t *testing.T) {
	type custom struct {
		Name string `json:"name"`
	}
	rendered := FormatJSON(map[string]any{
		"when":   custom{Name: "value"},
		"bytes":  []byte("hi"),
		"values": []int{1, 2, 3},
	}, 6000)
	data := decodeObject(t, rendered)
	when := data["when"].(map[string]any)
	if when["name"] != "value" {
		t.Fatalf("struct value = %#v", when)
	}
	if data["bytes"] != base64.StdEncoding.EncodeToString([]byte("hi")) {
		t.Fatalf("bytes = %v", data["bytes"])
	}
	if len(data["values"].([]any)) != 3 {
		t.Fatalf("values = %#v", data["values"])
	}
}

func mustAtoi(t *testing.T, value string) int {
	t.Helper()
	parsed, err := strconv.Atoi(value)
	if err != nil {
		t.Fatalf("Atoi(%q): %v", value, err)
	}
	return parsed
}
