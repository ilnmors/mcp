package services

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
)

// prometheusLabelName matches a conventional Prometheus label name.
var prometheusLabelName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// PrometheusEnabled reports whether services.prometheus.base_url is set.
func PrometheusEnabled(cfg *config.AppConfig) bool {
	return ServiceBaseURL(cfg, "prometheus") != ""
}

// RegisterPrometheus ports the admin-only Prometheus adapter (keyless).
func RegisterPrometheus(cat *catalog.Catalog, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) *catalog.Catalog {
	if cfg == nil || !PrometheusEnabled(cfg) {
		return cat
	}
	baseURL := ServiceBaseURL(cfg, "prometheus")
	maxChars := MaxChars(cfg)

	read := func(ctx context.Context, path string, params url.Values) (string, error) {
		response, err := DoRequest(ctx, cfg, httpClient, RequestOptions{
			BaseURL:    baseURL,
			Path:       path,
			Query:      params,
			NoRedirect: true,
		})
		if err != nil {
			return "", err
		}
		if err := response.EnsureSuccess(); err != nil {
			return "", err
		}
		body, err := response.JSON()
		if err != nil {
			return "", err
		}
		return FormatJSON(body, maxChars), nil
	}

	adminPost := func(ctx context.Context, path string, params url.Values) (string, error) {
		response, err := DoRequest(ctx, cfg, httpClient, RequestOptions{
			Method:     http.MethodPost,
			BaseURL:    baseURL,
			Path:       path,
			Query:      params,
			NoRedirect: true,
		})
		if err != nil {
			return "", err
		}
		if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusNotImplemented || response.StatusCode == http.StatusServiceUnavailable {
			return "Error: Prometheus admin API is unavailable; enable --web.enable-admin-api on the configured server.", nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return "", err
		}
		if response.StatusCode == http.StatusNoContent || len(response.Body) == 0 {
			return FormatJSON(map[string]any{"success": true}, maxChars), nil
		}
		body, err := response.JSON()
		if err != nil {
			return "", err
		}
		return FormatJSON(body, maxChars), nil
	}

	query := func(ctx context.Context, args map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		promql, err := StringArg(args, "promql", "")
		if err != nil {
			return ErrorResult("Error querying Prometheus", err), nil
		}
		response, err := DoRequest(ctx, cfg, httpClient, RequestOptions{
			BaseURL: baseURL,
			Path:    "/api/v1/query",
			Query:   url.Values{"query": {promql}},
		})
		if err != nil {
			return ErrorResult("Error querying Prometheus", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error querying Prometheus", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error querying Prometheus", err), nil
		}
		root, _ := ObjectValue(body)
		data, _ := ObjectValue(root["data"])
		results, ok := ArrayValue(data["result"])
		if !ok {
			results = []any{}
		}
		if len(results) > 40 {
			results = results[:40]
		}
		return FormatJSON(map[string]any{
			"resultType": data["resultType"],
			"count":      len(results),
			"result":     results,
		}, maxChars), nil
	}

	alertsList := func(ctx context.Context, args map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		state, err := StringArg(args, "state", "")
		if err != nil {
			return "Error: state must be firing, pending, or empty.", nil
		}
		alertname, err := StringArg(args, "alertname", "")
		if err != nil {
			return "Error: state must be firing, pending, or empty.", nil
		}
		if state != "" && state != "firing" && state != "pending" {
			return "Error: state must be firing, pending, or empty.", nil
		}
		response, err := DoRequest(ctx, cfg, httpClient, RequestOptions{
			BaseURL: baseURL,
			Path:    "/api/v1/alerts",
		})
		if err != nil {
			return ErrorResult("Error reading Prometheus alerts", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error reading Prometheus alerts", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error reading Prometheus alerts", err), nil
		}
		root, _ := ObjectValue(body)
		data, _ := ObjectValue(root["data"])
		alerts, ok := ArrayValue(data["alerts"])
		if !ok {
			alerts = []any{}
		}
		filtered := make([]any, 0, len(alerts))
		for _, raw := range alerts {
			alert, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			if state != "" {
				alertState, _ := ValueString(alert["state"])
				if alertState != state {
					continue
				}
			}
			if alertname != "" {
				labels, _ := ObjectValue(alert["labels"])
				labelName, _ := ValueString(labels["alertname"])
				if labelName != alertname {
					continue
				}
			}
			filtered = append(filtered, alert)
		}
		visible := filtered
		if len(visible) > 40 {
			visible = visible[:40]
		}
		return FormatJSON(map[string]any{"count": len(filtered), "alerts": visible}, maxChars), nil
	}

	downTargets := func(ctx context.Context, _ map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		response, err := DoRequest(ctx, cfg, httpClient, RequestOptions{
			BaseURL: baseURL,
			Path:    "/api/v1/targets",
			Query:   url.Values{"state": {"active"}},
		})
		if err != nil {
			return ErrorResult("Error checking Prometheus targets", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error checking Prometheus targets", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error checking Prometheus targets", err), nil
		}
		root, _ := ObjectValue(body)
		data, _ := ObjectValue(root["data"])
		targets, ok := ArrayValue(data["activeTargets"])
		if !ok {
			targets = []any{}
		}
		down := make([]any, 0, len(targets))
		for _, raw := range targets {
			target, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			health, _ := ValueString(target["health"])
			if health == "up" {
				continue
			}
			labels, _ := ObjectValue(target["labels"])
			down = append(down, map[string]any{
				"job":       labels["job"],
				"instance":  labels["instance"],
				"health":    target["health"],
				"lastError": target["lastError"],
			})
		}
		visible := down
		if len(visible) > 40 {
			visible = visible[:40]
		}
		return FormatJSON(map[string]any{
			"total_active": len(targets),
			"down_count":   len(down),
			"down":         visible,
		}, maxChars), nil
	}

	rangeQuery := func(ctx context.Context, args map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		promql, err := StringArg(args, "promql", "")
		if err != nil {
			return ErrorResult("Error querying Prometheus range", err), nil
		}
		start, err := StringArg(args, "start", "")
		if err != nil {
			return ErrorResult("Error querying Prometheus range", err), nil
		}
		end, err := StringArg(args, "end", "")
		if err != nil {
			return ErrorResult("Error querying Prometheus range", err), nil
		}
		stepSeconds, err := FloatArg(args, "step_seconds", 60)
		if err != nil {
			return ErrorResult("Error querying Prometheus range", err), nil
		}
		limit, err := IntArg(args, "limit", 20)
		if err != nil {
			return ErrorResult("Error querying Prometheus range", err), nil
		}
		first, err := prometheusTimestamp(start)
		if err != nil {
			return ErrorResult("Error querying Prometheus range", err), nil
		}
		last, err := prometheusTimestamp(end)
		if err != nil {
			return ErrorResult("Error querying Prometheus range", err), nil
		}
		if math.IsNaN(stepSeconds) || math.IsInf(stepSeconds, 0) || stepSeconds <= 0 || last < first {
			return ErrorResult("Error querying Prometheus range", NewValueError("end must not precede start; step_seconds must be finite and positive")), nil
		}
		if math.Floor((last-first)/stepSeconds)+1 > 1000 {
			return ErrorResult("Error querying Prometheus range", NewValueError("increase step_seconds to request at most 1000 points per series")), nil
		}
		if strings.TrimSpace(promql) == "" || RuneLen(promql) > 4096 {
			return ErrorResult("Error querying Prometheus range", NewValueError("provide a nonempty PromQL query of at most 4096 characters")), nil
		}
		query := url.Values{
			"query": {promql},
			"start": {start},
			"end":   {end},
			"step":  {strconv.FormatFloat(stepSeconds, 'g', -1, 64)},
			"limit": {strconv.Itoa(clampPrometheusLimit(limit))},
		}
		result, err := read(ctx, "/api/v1/query_range", query)
		if err != nil {
			return ErrorResult("Error querying Prometheus range", err), nil
		}
		return result, nil
	}

	metadata := func(ctx context.Context, path string, selectors []string, start, end string, limit int) (string, error) {
		if len(selectors) > 0 && (len(selectors) > 20 || invalidPrometheusSelectors(selectors)) {
			return "", NewValueError("provide at most 20 nonempty selectors of at most 4096 characters")
		}
		params := url.Values{}
		for _, selector := range selectors {
			params.Add("match[]", selector)
		}
		var startValue, endValue float64
		haveStart, haveEnd := false, false
		if start != "" {
			parsed, err := prometheusTimestamp(start)
			if err != nil {
				return "", err
			}
			startValue, haveStart = parsed, true
			params.Add("start", start)
		}
		if end != "" {
			parsed, err := prometheusTimestamp(end)
			if err != nil {
				return "", err
			}
			endValue, haveEnd = parsed, true
			params.Add("end", end)
		}
		if haveStart && haveEnd && endValue < startValue {
			return "", NewValueError("end must not precede start")
		}
		params.Add("limit", strconv.Itoa(clampPrometheusLimit(limit)))
		return read(ctx, path, params)
	}

	parseMetadataArgs := func(args map[string]any) ([]string, string, string, int, error) {
		selectors, _, err := StringSliceArg(args, "selectors")
		if err != nil {
			return nil, "", "", 0, err
		}
		start, err := StringArg(args, "start", "")
		if err != nil {
			return nil, "", "", 0, err
		}
		end, err := StringArg(args, "end", "")
		if err != nil {
			return nil, "", "", 0, err
		}
		limit, err := IntArg(args, "limit", 100)
		if err != nil {
			return nil, "", "", 0, err
		}
		return selectors, start, end, limit, nil
	}

	labelsList := func(ctx context.Context, args map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		selectors, start, end, limit, err := parseMetadataArgs(args)
		if err != nil {
			return ErrorResult("Error reading Prometheus labels", err), nil
		}
		result, err := metadata(ctx, "/api/v1/labels", selectors, start, end, limit)
		if err != nil {
			return ErrorResult("Error reading Prometheus labels", err), nil
		}
		return result, nil
	}

	labelValuesList := func(ctx context.Context, args map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		label, err := StringArg(args, "label", "")
		if err != nil || !prometheusLabelName.MatchString(label) {
			return ErrorResult("Error reading Prometheus label values", NewValueError("invalid label name")), nil
		}
		selectors, start, end, limit, err := parseMetadataArgs(args)
		if err != nil {
			return ErrorResult("Error reading Prometheus label values", err), nil
		}
		result, err := metadata(ctx, "/api/v1/label/"+label+"/values", selectors, start, end, limit)
		if err != nil {
			return ErrorResult("Error reading Prometheus label values", err), nil
		}
		return result, nil
	}

	seriesList := func(ctx context.Context, args map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		selectors, start, end, limit, err := parseMetadataArgs(args)
		if err != nil {
			return ErrorResult("Error reading Prometheus series", err), nil
		}
		if len(selectors) == 0 {
			return ErrorResult("Error reading Prometheus series", NewValueError("at least one selector is required")), nil
		}
		result, err := metadata(ctx, "/api/v1/series", selectors, start, end, limit)
		if err != nil {
			return ErrorResult("Error reading Prometheus series", err), nil
		}
		return result, nil
	}

	snapshotCreate := func(ctx context.Context, args map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		skipHead, err := BoolArg(args, "skip_head", false)
		if err != nil {
			return ErrorResult("Error changing Prometheus data", err), nil
		}
		result, err := adminPost(ctx, "/api/v1/admin/tsdb/snapshot", url.Values{"skip_head": {strconv.FormatBool(skipHead)}})
		if err != nil {
			return ErrorResult("Error changing Prometheus data", err), nil
		}
		return result, nil
	}

	seriesDelete := func(ctx context.Context, args map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		selectors, _, err := StringSliceArg(args, "selectors")
		if err != nil {
			return "Error: provide 1..20 nonempty series selectors, each at most 4096 characters.", nil
		}
		if len(selectors) == 0 || len(selectors) > 20 || invalidPrometheusSelectors(selectors) {
			return "Error: provide 1..20 nonempty series selectors, each at most 4096 characters.", nil
		}
		start, err := StringArg(args, "start", "")
		if err != nil {
			return "Error: explicit start and end timestamps are required.", nil
		}
		end, err := StringArg(args, "end", "")
		if err != nil {
			return "Error: explicit start and end timestamps are required.", nil
		}
		if strings.TrimSpace(start) == "" || strings.TrimSpace(end) == "" || RuneLen(start) > 100 || RuneLen(end) > 100 {
			return "Error: explicit start and end timestamps are required.", nil
		}
		params := url.Values{}
		for _, selector := range selectors {
			params.Add("match[]", selector)
		}
		params.Add("start", start)
		params.Add("end", end)
		result, err := adminPost(ctx, "/api/v1/admin/tsdb/delete_series", params)
		if err != nil {
			return ErrorResult("Error changing Prometheus data", err), nil
		}
		return result, nil
	}

	tombstonesClean := func(ctx context.Context, _ map[string]any) (any, error) {
		if err := RequireAdmin(ctx); err != nil {
			return nil, err
		}
		result, err := adminPost(ctx, "/api/v1/admin/tsdb/clean_tombstones", nil)
		if err != nil {
			return ErrorResult("Error changing Prometheus data", err), nil
		}
		return result, nil
	}

	const readAnnotations = true
	tools := []catalog.ToolDef{Tool("prometheus_query", "Run a read-only instant PromQL query against Prometheus (admin-only).",
		readAnnotations, false, true, false,
		SchemaObject([]string{"promql"}, map[string]any{
			"promql": PropString("PromQL expression to evaluate."),
		}), query),
		Tool("prometheus_alerts_list", "List active firing or pending Prometheus alerts (admin-only).",
			true, false, true, false,
			SchemaObject(nil, map[string]any{
				"state":     PropStringDefault("Optional state filter: firing or pending.", ""),
				"alertname": PropStringDefault("Optional exact alertname label filter.", ""),
			}), alertsList),
		Tool("prometheus_down_targets_list", "List scrape targets whose health is not 'up' in Prometheus (admin-only).",
			true, false, true, false,
			SchemaObject(nil, map[string]any{}), downTargets),
		Tool("prometheus_range_query", "Evaluate PromQL over an explicit interval (Unix seconds or timezone-qualified RFC3339); at most 1000 points per series.",
			true, false, true, false,
			SchemaObject([]string{"promql", "start", "end"}, map[string]any{
				"promql":       PropString("PromQL expression to evaluate."),
				"start":        PropString("Start time as Unix seconds or RFC3339 with timezone."),
				"end":          PropString("End time as Unix seconds or RFC3339 with timezone."),
				"step_seconds": map[string]any{"type": "number", "description": "Resolution step in seconds.", "default": 60},
				"limit":        PropIntDefault("Maximum number of series to return (1..100).", 20),
			}), rangeQuery),
		Tool("prometheus_labels_list", "Discover metric label names, optionally restricted to selectors and a time range (admin-only).",
			true, false, true, false,
			SchemaObject(nil, map[string]any{
				"selectors": PropStringArrayNull("Optional series selectors (match[]), at most 20."),
				"start":     PropStringDefault("Optional start time.", ""),
				"end":       PropStringDefault("Optional end time.", ""),
				"limit":     PropIntDefault("Maximum labels to request (1..100).", 100),
			}), labelsList),
		Tool("prometheus_label_values_list", "Discover values for one conventional Prometheus label name (including __name__) (admin-only).",
			true, false, true, false,
			SchemaObject([]string{"label"}, map[string]any{
				"label":     PropString("Label name such as job or __name__."),
				"selectors": PropStringArrayNull("Optional series selectors (match[]), at most 20."),
				"start":     PropStringDefault("Optional start time.", ""),
				"end":       PropStringDefault("Optional end time.", ""),
				"limit":     PropIntDefault("Maximum values to request (1..100).", 100),
			}), labelValuesList),
		Tool("prometheus_series_list", "List matching time-series label sets; requires at least one selector (admin-only).",
			true, false, true, false,
			SchemaObject([]string{"selectors"}, map[string]any{
				"selectors": PropStringArray("One or more series selectors (match[])."),
				"start":     PropStringDefault("Optional start time.", ""),
				"end":       PropStringDefault("Optional end time.", ""),
				"limit":     PropIntDefault("Maximum series to request (1..100).", 100),
			}), seriesList),
		Tool("prometheus_snapshot_create", "Create a TSDB snapshot (admin-only; backend --web.enable-admin-api required).",
			false, false, false, false,
			SchemaObject(nil, map[string]any{
				"skip_head": PropBoolDefault("Skip data in the head block.", false),
			}), snapshotCreate),
		Tool("prometheus_series_delete", "Delete matching metric samples in an explicit time range (admin API required).",
			false, true, true, false,
			SchemaObject([]string{"selectors", "start", "end"}, map[string]any{
				"selectors": PropStringArray("1..20 nonempty series selectors (match[])."),
				"start":     PropString("Explicit start timestamp."),
				"end":       PropString("Explicit end timestamp."),
			}), seriesDelete),
		Tool("prometheus_tombstones_clean", "Physically remove samples previously marked deleted (admin API required).",
			false, true, true, false,
			SchemaObject(nil, map[string]any{}), tombstonesClean),
	}
	return AppendTools(cat, tools...)
}

var _ ServiceRegistrar = RegisterPrometheus

func clampPrometheusLimit(limit int) int {
	if limit < 1 {
		return 1
	}
	if limit > 100 {
		return 100
	}
	return limit
}

func invalidPrometheusSelectors(selectors []string) bool {
	for _, selector := range selectors {
		if strings.TrimSpace(selector) == "" || RuneLen(selector) > 4096 {
			return true
		}
	}
	return false
}

// prometheusTimestamp accepts Unix seconds (finite) or a timezone-qualified
// ISO 8601/RFC3339 timestamp, as the Python adapter does.
func prometheusTimestamp(value string) (float64, error) {
	text := strings.TrimSpace(value)
	if number, err := strconv.ParseFloat(text, 64); err == nil {
		if math.IsNaN(number) || math.IsInf(number, 0) {
			return 0, NewValueError("timestamps must be finite")
		}
		return number, nil
	}
	normalized := strings.ReplaceAll(text, "Z", "+00:00")
	withZone := []string{
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05.999999999Z0700",
		"2006-01-02T15:04:05Z0700",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
	}
	for _, layout := range withZone {
		if parsed, err := time.Parse(layout, normalized); err == nil {
			return float64(parsed.Unix()) + float64(parsed.Nanosecond())/1e9, nil
		}
	}
	withoutZone := []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range withoutZone {
		if _, err := time.Parse(layout, text); err == nil {
			return 0, NewValueError("timestamps must include a timezone")
		}
	}
	return 0, NewValueError("invalid timestamp: %s", value)
}
