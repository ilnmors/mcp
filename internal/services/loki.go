package services

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/limits"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
)

// DefaultExcludedLogUnits are always excluded regardless of configuration.
var DefaultExcludedLogUnits = []string{"openwebui", "quartermaster"}

var lokiSafeIdent = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// LokiEnabled reports whether services.loki.base_url is set.
func LokiEnabled(cfg *config.AppConfig) bool {
	return ServiceBaseURL(cfg, "loki") != ""
}

// lokiExcludedUnits merges the hard-coded privacy guard with configured units.
func lokiExcludedUnits(cfg *config.AppConfig) []string {
	configured := ServiceStringList(cfg, "loki", "excluded_units")
	seen := make(map[string]struct{}, len(DefaultExcludedLogUnits)+len(configured))
	out := make([]string, 0, len(DefaultExcludedLogUnits)+len(configured))
	for _, unit := range append(append([]string{}, DefaultExcludedLogUnits...), configured...) {
		unit = strings.ToLower(strings.TrimSpace(unit))
		if unit == "" {
			continue
		}
		if _, ok := seen[unit]; ok {
			continue
		}
		seen[unit] = struct{}{}
		out = append(out, unit)
	}
	return out
}

// GuardLogQL adds the privacy matchers to every real stream selector while
// leaving braces inside quoted strings alone.
func GuardLogQL(query string, excluded []string) (string, error) {
	if strings.TrimSpace(query) == "" || RuneLen(query) > 4096 || strings.ContainsRune(query, 0) {
		return "", NewValueError("provide a nonempty LogQL query of at most 4096 characters")
	}
	matchers := make([]string, 0, len(excluded)*3)
	for _, name := range excluded {
		quoted := JSONString("(?i).*" + regexp.QuoteMeta(name) + ".*")
		for _, label := range []string{"unit", "container_name", "service_name"} {
			matchers = append(matchers, label+"!~"+quoted)
		}
	}
	joinedMatchers := strings.Join(matchers, ", ")

	out := make([]rune, 0, len(query)+len(joinedMatchers)*2)
	var quote rune
	escaped := false
	selectorStart := -1
	selectors := 0
	for _, char := range query {
		if quote != 0 {
			out = append(out, char)
			if escaped {
				escaped = false
			} else if char == '\\' && quote != '`' {
				escaped = true
			} else if char == quote {
				quote = 0
			}
			continue
		}
		switch char {
		case '"', '\'', '`':
			quote = char
		case '{':
			if selectorStart >= 0 {
				return "", NewValueError("nested stream selectors are not supported")
			}
			selectorStart = len(out) + 1
		case '}':
			if selectorStart < 0 {
				return "", NewValueError("unmatched selector brace")
			}
			content := strings.TrimSpace(string(out[selectorStart:]))
			if strings.HasSuffix(content, ",") {
				return "", NewValueError("stream selector must not end with a comma")
			}
			if content != "" {
				out = append(out, []rune(", "+joinedMatchers)...)
			} else {
				out = append(out, []rune(joinedMatchers)...)
			}
			selectorStart = -1
			selectors++
		}
		out = append(out, char)
	}
	if quote != 0 || selectorStart >= 0 || selectors < 1 || selectors > 10 {
		return "", NewValueError("provide 1..10 complete stream selectors with balanced quotes")
	}
	return string(out), nil
}

// RegisterLoki ports the admin-only Loki adapter (keyless). Every selector,
// including free LogQL metrics queries, receives the privacy exclusions.
func RegisterLoki(cat *catalog.Catalog, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) *catalog.Catalog {
	if cfg == nil || !LokiEnabled(cfg) {
		return cat
	}
	baseURL := ServiceBaseURL(cfg, "loki")
	maxChars := MaxChars(cfg)
	excluded := lokiExcludedUnits(cfg)
	headers := http.Header{}
	if tenant := strings.TrimSpace(configString(cfg, "loki", "tenant")); tenant != "" {
		headers.Set("X-Scope-OrgID", tenant)
	}

	queryLogs := func(ctx context.Context, args map[string]any, errorsOnly bool) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		host, err := StringArg(args, "host", "")
		if err != nil {
			return ErrorResult("Error querying Loki", err), nil
		}
		unit, err := StringArg(args, "unit", "")
		if err != nil {
			return ErrorResult("Error querying Loki", err), nil
		}
		minutes, err := IntArg(args, "minutes", 30)
		if err != nil {
			return ErrorResult("Error querying Loki", err), nil
		}
		limit, err := IntArg(args, "limit", 30)
		if err != nil {
			return ErrorResult("Error querying Loki", err), nil
		}
		contains := ""
		if !errorsOnly {
			contains, err = StringArg(args, "contains", "")
			if err != nil {
				return ErrorResult("Error querying Loki", err), nil
			}
		}
		if trimmed := strings.TrimSpace(unit); trimmed != "" {
			lowerUnit := strings.ToLower(trimmed)
			if !lokiSafeIdent.MatchString(lowerUnit) {
				return "Error: invalid unit name.", nil
			}
			for _, name := range excluded {
				if strings.Contains(lowerUnit, name) {
					return "Refused: unit " + PyRepr(unit) + " is excluded to protect AI prompt/content privacy.", nil
				}
			}
		}
		if trimmed := strings.TrimSpace(host); trimmed != "" && !lokiSafeIdent.MatchString(trimmed) {
			return "Error: invalid host name.", nil
		}

		selectors := make([]string, 0, 8)
		if host := strings.TrimSpace(host); host != "" {
			selectors = append(selectors, `host="`+host+`"`)
		}
		if unit := strings.TrimSpace(unit); unit != "" {
			selectors = append(selectors, `unit=~".*`+regexp.QuoteMeta(unit)+`.*"`)
		} else {
			selectors = append(selectors, `job=~".+"`)
		}
		for _, name := range excluded {
			escapedName := regexp.QuoteMeta(name)
			for _, label := range []string{"unit", "container_name", "service_name"} {
				selectors = append(selectors, label+`!~"(?i).*`+escapedName+`.*"`)
			}
		}
		logql := "{" + strings.Join(selectors, ", ") + "}"
		if errorsOnly {
			logql += ` |~ "(?i)(error|fatal|panic|crit|fail)"`
		}
		if contains != "" {
			if RuneLen(contains) > 1000 {
				return "Error: contains is limited to 1000 characters.", nil
			}
			logql += " |= " + JSONString(contains)
		}

		now := time.Now().UnixNano()
		start := now - int64(clampLokiMinutes(minutes))*60*1_000_000_000
		response, err := DoRequest(ctx, cfg, httpClient, RequestOptions{
			BaseURL: baseURL,
			Path:    "/loki/api/v1/query_range",
			Headers: headers,
			Query: url.Values{
				"query":     {logql},
				"start":     {strconv.FormatInt(start, 10)},
				"end":       {strconv.FormatInt(now, 10)},
				"limit":     {strconv.Itoa(clampLokiLimit(limit))},
				"direction": {"backward"},
			},
		})
		if err != nil {
			return ErrorResult("Error querying Loki", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error querying Loki", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error querying Loki", err), nil
		}
		entries, err := lokiEntries(body)
		if err != nil {
			return ErrorResult("Error querying Loki", err), nil
		}
		if len(entries) > 50 {
			entries = entries[:50]
		}
		return FormatJSON(map[string]any{"logql": logql, "count": len(entries), "entries": entries}, maxChars), nil
	}

	errorsQuery := func(ctx context.Context, args map[string]any) (any, error) {
		return queryLogs(ctx, args, true)
	}
	logsQuery := func(ctx context.Context, args map[string]any) (any, error) {
		return queryLogs(ctx, args, false)
	}

	logqlQuery := func(ctx context.Context, args map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		query, err := StringArg(args, "query", "")
		if err != nil {
			return ErrorResult("Error querying Loki LogQL", err), nil
		}
		minutes, err := IntArg(args, "minutes", 30)
		if err != nil {
			return ErrorResult("Error querying Loki LogQL", err), nil
		}
		limit, err := IntArg(args, "limit", 30)
		if err != nil {
			return ErrorResult("Error querying Loki LogQL", err), nil
		}
		stepSeconds, err := IntArg(args, "step_seconds", 60)
		if err != nil {
			return ErrorResult("Error querying Loki LogQL", err), nil
		}
		guarded, err := GuardLogQL(query, excluded)
		if err != nil {
			return ErrorResult("Error querying Loki LogQL", err), nil
		}
		end := time.Now().UnixNano()
		start := end - int64(clampLokiMinutes(minutes))*60*1_000_000_000
		response, err := DoRequest(ctx, cfg, httpClient, RequestOptions{
			BaseURL:    baseURL,
			Path:       "/loki/api/v1/query_range",
			Headers:    headers,
			NoRedirect: true,
			Query: url.Values{
				"query":     {guarded},
				"start":     {strconv.FormatInt(start, 10)},
				"end":       {strconv.FormatInt(end, 10)},
				"limit":     {strconv.Itoa(clampLokiLimit(limit))},
				"step":      {strconv.Itoa(clampLokiStep(stepSeconds))},
				"direction": {"backward"},
			},
		})
		if err != nil {
			return ErrorResult("Error querying Loki LogQL", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error querying Loki LogQL", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error querying Loki LogQL", err), nil
		}
		merged := map[string]any{"logql": guarded}
		if object, ok := ObjectValue(body); ok {
			for key, value := range object {
				merged[key] = value
			}
		}
		return FormatJSON(merged, maxChars), nil
	}

	logsWrite := func(ctx context.Context, args map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		labels, labelsPresent, err := StringMapArg(args, "labels")
		if err != nil {
			return "Error: provide 1..20 valid labels with values at most 1024 characters.", nil
		}
		if !labelsPresent || len(labels) == 0 || len(labels) > 20 {
			return "Error: provide 1..20 valid labels with values at most 1024 characters.", nil
		}
		for key, value := range labels {
			if !prometheusLabelName.MatchString(key) || RuneLen(value) > 1024 {
				return "Error: provide 1..20 valid labels with values at most 1024 characters.", nil
			}
		}
		for _, key := range []string{"unit", "container_name", "service_name"} {
			lowerValue := strings.ToLower(labels[key])
			for _, name := range excluded {
				if strings.Contains(lowerValue, name) {
					return "Error: private AI log streams are excluded.", nil
				}
			}
		}
		lines, linesPresent, err := StringSliceArg(args, "lines")
		if err != nil {
			return "Error: provide 1..100 nonempty log lines, each at most 4096 characters.", nil
		}
		if !linesPresent || len(lines) == 0 || len(lines) > 100 {
			return "Error: provide 1..100 nonempty log lines, each at most 4096 characters.", nil
		}
		totalBytes := 0
		for _, line := range lines {
			if line == "" || RuneLen(line) > 4096 {
				return "Error: provide 1..100 nonempty log lines, each at most 4096 characters.", nil
			}
			totalBytes += len(line)
		}
		if totalBytes > 262144 {
			return "Error: log payload exceeds 256 KiB.", nil
		}
		timestamp, err := StringArg(args, "timestamp_ns", "")
		if err != nil {
			return "Error: timestamp_ns must be a positive nanosecond Unix timestamp.", nil
		}
		var start int64
		if timestamp != "" {
			if !isASCIIDigits(timestamp) || RuneLen(timestamp) > 20 {
				return "Error: timestamp_ns must be a positive nanosecond Unix timestamp.", nil
			}
			parsed, err := strconv.ParseInt(timestamp, 10, 64)
			if err != nil || parsed <= 0 {
				return "Error: timestamp_ns must be a positive nanosecond Unix timestamp.", nil
			}
			start = parsed
		} else {
			start = time.Now().UnixNano()
		}
		values := make([]any, 0, len(lines))
		for index, line := range lines {
			values = append(values, []any{strconv.FormatInt(start+int64(index), 10), line})
		}
		payload := map[string]any{"streams": []any{map[string]any{"stream": labels, "values": values}}}
		response, err := DoRequest(ctx, cfg, httpClient, RequestOptions{
			Method:     http.MethodPost,
			BaseURL:    baseURL,
			Path:       "/loki/api/v1/push",
			Headers:    headers,
			JSONBody:   payload,
			NoRedirect: true,
		})
		if err != nil {
			return ErrorResult("Error writing Loki logs", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error writing Loki logs", err), nil
		}
		return FormatJSON(map[string]any{"success": true, "count": len(lines), "labels": labels}, maxChars), nil
	}

	tools := []catalog.ToolDef{
		Tool("loki_errors_query", "Read recent error logs (admin-only; excludes private AI streams).",
			true, false, true, false,
			SchemaObject(nil, map[string]any{
				"host":    PropStringDefault("Optional host label filter.", ""),
				"unit":    PropStringDefault("Optional systemd unit/container name filter.", ""),
				"minutes": PropIntDefault("Look-back window in minutes (1..1440).", 30),
				"limit":   PropIntDefault("Maximum log lines (1..50).", 30),
			}), errorsQuery),
		Tool("loki_logs_query", "Read recent logs with an optional literal text filter; private AI streams excluded (admin-only).",
			true, false, true, false,
			SchemaObject(nil, map[string]any{
				"host":     PropStringDefault("Optional host label filter.", ""),
				"unit":     PropStringDefault("Optional systemd unit/container name filter.", ""),
				"contains": PropStringDefault("Optional literal text that every line must contain.", ""),
				"minutes":  PropIntDefault("Look-back window in minutes (1..1440).", 30),
				"limit":    PropIntDefault("Maximum log lines (1..50).", 30),
			}), logsQuery),
		Tool("loki_logql_query", "Run LogQL over recent logs/metrics, adding mandatory private-AI-stream exclusions to EVERY selector (admin-only).",
			true, false, true, false,
			SchemaObject([]string{"query"}, map[string]any{
				"query":        PropString("LogQL query with 1..10 complete stream selectors."),
				"minutes":      PropIntDefault("Look-back window in minutes (1..1440).", 30),
				"limit":        PropIntDefault("Maximum log lines (1..50).", 30),
				"step_seconds": PropIntDefault("Query step in seconds (1..86400).", 60),
			}), logqlQuery),
		Tool("loki_logs_write", "Append labelled log entries to Loki (admin-only; timestamps are nanosecond strings).",
			false, false, false, false,
			SchemaObject([]string{"labels", "lines"}, map[string]any{
				"labels":       PropStringMap("Stream labels (1..20 valid label names)."),
				"lines":        PropStringArray("Log lines (1..100, each at most 4096 characters)."),
				"timestamp_ns": PropStringDefault("Optional positive nanosecond Unix timestamp.", ""),
			}), logsWrite),
	}
	return AppendTools(cat, tools...)
}

var _ ServiceRegistrar = RegisterLoki

func clampLokiMinutes(minutes int) int {
	if minutes < 1 {
		return 1
	}
	if minutes > 1440 {
		return 1440
	}
	return minutes
}

func clampLokiLimit(limit int) int {
	if limit < 1 {
		return 1
	}
	if limit > 50 {
		return 50
	}
	return limit
}

func clampLokiStep(step int) int {
	if step < 1 {
		return 1
	}
	if step > 86400 {
		return 86400
	}
	return step
}

func isASCIIDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func configString(cfg *config.AppConfig, service, key string) string {
	value := ServiceSetting(cfg, service, key)
	if value == nil {
		return ""
	}
	if text, ok := ValueString(value); ok {
		return text
	}
	return PyString(value)
}

// lokiEntries flattens Loki streams into model-facing log entries.
func lokiEntries(body any) ([]any, error) {
	root, _ := ObjectValue(body)
	data, _ := ObjectValue(root["data"])
	streams, ok := ArrayValue(data["result"])
	if !ok {
		return []any{}, nil
	}
	entries := make([]any, 0, len(streams))
	for _, rawStream := range streams {
		stream, ok := ObjectValue(rawStream)
		if !ok {
			continue
		}
		labels, _ := ObjectValue(stream["stream"])
		values, ok := ArrayValue(stream["values"])
		if !ok {
			continue
		}
		for _, rawPair := range values {
			pair, ok := ArrayValue(rawPair)
			if !ok || len(pair) != 2 {
				return nil, NewValueError("unexpected Loki stream values")
			}
			entries = append(entries, map[string]any{
				"ts":   pair[0],
				"host": labels["host"],
				"unit": FirstTruthy(labels["unit"], labels["container_name"]),
				"line": limits.TruncateText(PyString(pair[1]), 400),
			})
		}
	}
	return entries, nil
}
