// Package discovery implements the compact-catalog discovery routers:
// tools_search, service_read and service_write.
//
// The Python original decorates tools on a live FastMCP instance; this port
// takes an explicit catalog plus the request user, which keeps the routers
// testable and free of server globals.
package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/searchindex"
	"github.com/ilnmors/ilnmors-mcp/internal/usage"
)

// DefaultMaxChars is the model-facing output budget when the caller passes a
// non-positive maxChars.
const DefaultMaxChars = 6000

const (
	maxQueryRunes = 256
	maxLimit      = 10
	defaultLimit  = 10
)

// Access filters tools_search results by access class.
type Access string

// Supported access filters.
const (
	AccessAll   Access = "all"
	AccessRead  Access = "read"
	AccessWrite Access = "write"
)

// Valid reports whether the access filter is one of the supported values.
func (a Access) Valid() bool {
	switch a {
	case AccessAll, AccessRead, AccessWrite:
		return true
	}
	return false
}

// ErrBadRequest marks invalid tools_search arguments.
var ErrBadRequest = errors.New("invalid tools_search arguments")

var serviceHints = map[string]string{
	"oxicloud": "calendars, contacts and files",
	"kaneo":    "TODO/Kanban workspaces, projects, columns and tasks",
	"outline":  "wiki documents", "bookstack": "books, chapters and pages",
	"linkding": "bookmarks", "immich": "photos and albums", "readur": "OCR documents, search and labels",
	"sure": "personal finance", "tandoor": "recipes, meals and shopping",
	"mastodon": "social posts", "forgejo": "Git repositories and issues",
	"prometheus": "metrics", "loki": "logs",
}

// SearchRequest holds the validated tools_search arguments. Limit 0 selects
// the default of 10; IncludeSchema nil auto-includes the schema when the query
// matches exactly one tool.
type SearchRequest struct {
	Query         string
	Limit         int
	Offset        int
	IncludeSchema *bool
	Access        Access
}

// Meta is the derived _meta block attached to every tool row.
type Meta struct {
	DisplayName string `json:"display_name"`
	Access      string `json:"access"`
	CallVia     string `json:"call_via"`
}

// ToolRow is one model-facing tool record.
type ToolRow struct {
	Name        string                  `json:"name"`
	Title       string                  `json:"title,omitempty"`
	Description string                  `json:"description,omitempty"`
	InputSchema json.RawMessage         `json:"inputSchema,omitempty"`
	Annotations catalog.ToolAnnotations `json:"annotations"`
	Meta        Meta                    `json:"_meta"`
}

// SearchFilter echoes the applied filter.
type SearchFilter struct {
	Query  string `json:"query"`
	Access Access `json:"access"`
}

// SearchResult is the tools_search payload.
type SearchResult struct {
	Matched       int                     `json:"matched"`
	Count         int                     `json:"count"`
	Offset        int                     `json:"offset"`
	HasMore       bool                    `json:"has_more"`
	NextOffset    *int                    `json:"next_offset"`
	Tools         []ToolRow               `json:"tools"`
	ServiceCounts map[string]ServiceCount `json:"service_counts"`
	CallerScopes  []string                `json:"caller_scopes"`
	Filter        SearchFilter            `json:"filter"`
	NextAction    string                  `json:"next_action"`
}

// ServiceCount is the visible read/write inventory of one service.
type ServiceCount struct {
	Read  int `json:"read"`
	Write int `json:"write"`
}

// ServiceCounts aggregates the visible tools per known service. Tool services
// outside usage.ServiceDomains (for example the health tool) are skipped.
func ServiceCounts(tools []catalog.ToolDef) map[string]ServiceCount {
	counts := make(map[string]ServiceCount, len(usage.ServiceDomains))
	for _, tool := range tools {
		service := tool.ServiceName()
		if _, known := usage.ServiceDomains[service]; !known {
			continue
		}
		count := counts[service]
		if tool.ReadOnly {
			count.Read++
		} else {
			count.Write++
		}
		counts[service] = count
	}
	return counts
}

// Services returns the sorted service names present in the catalog. Router and
// health tools are skipped, mirroring the Python originals set captured before
// discovery.register ran.
func Services(cat *catalog.Catalog) []string {
	set := reqctx.NewStringSet()
	for _, tool := range cat.List() {
		if catalog.IsCompactName(tool.Name) {
			continue
		}
		set.Add(tool.ServiceName())
	}
	return set.Sorted()
}

// ServiceList renders the service names as a comma-separated list.
func ServiceList(cat *catalog.Catalog) string {
	return strings.Join(Services(cat), ", ")
}

// ServiceGuide renders "name=hint" pairs for the tools_search description.
func ServiceGuide(cat *catalog.Catalog) string {
	services := Services(cat)
	parts := make([]string, 0, len(services))
	for _, service := range services {
		hint := serviceHints[service]
		if hint == "" {
			hint = service
		}
		parts = append(parts, service+"="+hint)
	}
	return strings.Join(parts, "; ")
}

// SearchDescription is the model-facing description of tools_search.
func SearchDescription(cat *catalog.Catalog) string {
	return fmt.Sprintf("Find tools here: %s. Search English/Korean service/object/action words; singular/plural and canonical aliases work. Use access=write for writes. service_counts is the complete visible inventory; filtered pages are NOT all capabilities. Search an exact returned name for arguments, then service_read/write. Never guess names/use display_file. Page with next_offset; zero matches broaden once then stop. Health: %s.",
		ServiceGuide(cat), catalog.HealthToolName)
}

// ReadDescription is the model-facing description of service_read.
func ReadDescription(cat *catalog.Catalog) string {
	return fmt.Sprintf("Run a read-only %s tool: first tools_search for the exact name/schema, then pass tool_name and arguments. On error follow next_action; never repeat unchanged failures or substitute file/chat tools.",
		ServiceList(cat))
}

// WriteDescription is the model-facing description of service_write.
func WriteDescription(cat *catalog.Catalog) string {
	return fmt.Sprintf("Run a %s write tool only for a user-requested change and write scope. Discover exact name/schema first. Never repeat unchanged failures; verify state before retrying an uncertain write.",
		ServiceList(cat))
}

// Search runs tools_search over cat for user.
//
// cat holds the native tools of one domain, health included; the router tools
// themselves are never returned. Results are paginated with offset/next_offset
// and trimmed so a complete schema record fits the maxChars budget; a row is
// never shortened.
func Search(cat *catalog.Catalog, user reqctx.RequestUser, req SearchRequest, maxChars int) (*SearchResult, error) {
	if req.Access == "" {
		req.Access = AccessAll
	}
	if !req.Access.Valid() {
		return nil, fmt.Errorf("%w: access must be all, read or write", ErrBadRequest)
	}
	if utf8.RuneCountInString(req.Query) > maxQueryRunes || req.Offset < 0 {
		return nil, fmt.Errorf("%w: query <=256 characters, offset >=0 and limit 1..10 are required", ErrBadRequest)
	}
	if req.Limit == 0 {
		req.Limit = defaultLimit
	}
	if req.Limit < 1 || req.Limit > maxLimit {
		return nil, fmt.Errorf("%w: query <=256 characters, offset >=0 and limit 1..10 are required", ErrBadRequest)
	}
	if maxChars <= 0 {
		maxChars = DefaultMaxChars
	}

	scopes := user.EffectiveScopes()
	visible := cat.Visible(scopes)
	counts := ServiceCounts(visible)

	eligible := make([]catalog.ToolDef, 0, len(visible))
	for _, tool := range visible {
		// The Python originals set predates discovery.register, so the routers
		// themselves never appear as search results; health does.
		if tool.Name != catalog.HealthToolName && catalog.IsCompactName(tool.Name) {
			continue
		}
		if req.Access == AccessAll || searchindex.Describe(tool).Access == string(req.Access) {
			eligible = append(eligible, tool)
		}
	}
	matched := searchindex.Search(eligible, req.Query)

	wantSchema := len(matched) == 1
	if req.IncludeSchema != nil {
		wantSchema = *req.IncludeSchema
	}

	available := reqctx.NewStringSet(Services(cat)...)
	requestedService := ""
	if services := searchindex.QueryServices(req.Query); len(services) > 0 {
		requestedService = services[0]
	}

	var nextAction string
	switch {
	case len(matched) == 0:
		if requestedService != "" && !available.Has(requestedService) {
			if domain := usage.ServiceDomains[requestedService]; domain != "" {
				nextAction = fmt.Sprintf("%s belongs to /mcp/%s. ", requestedService, domain)
			}
		}
		nextAction += "Broaden once to the service name in its available connector; if still empty, stop and report unavailable. Do not invent tool names or use file/chat tools."
	case wantSchema:
		nextAction = "Use each returned exact name and inputSchema via service_read for readOnlyHint=true, otherwise service_write with write scope and user intent. Never guess arguments."
	default:
		nextAction = "Search one returned exact name to get inputSchema, then use service_read/write. Continue catalog pages with next_offset only while has_more."
	}
	nextAction += " Filtered matches are not the service inventory; see service_counts. For all service tools search its name with access=all."

	result := &SearchResult{
		Matched:       len(matched),
		Offset:        req.Offset,
		ServiceCounts: counts,
		CallerScopes:  scopes.Sorted(),
		Filter:        SearchFilter{Query: req.Query, Access: req.Access},
		NextAction:    nextAction,
		Tools:         make([]ToolRow, 0, req.Limit),
	}

	start := req.Offset
	if start > len(matched) {
		start = len(matched)
	}
	end := start + req.Limit
	if end > len(matched) {
		end = len(matched)
	}
	for _, tool := range matched[start:end] {
		row := newRow(tool, wantSchema)
		candidate := *result
		candidate.Tools = append(append([]ToolRow{}, result.Tools...), row)
		candidate.Count = len(candidate.Tools)
		candidate.HasMore = req.Offset+len(candidate.Tools) < len(matched)
		if candidate.HasMore {
			next := req.Offset + len(candidate.Tools)
			candidate.NextOffset = &next
		}
		if compactJSONSize(candidate) > maxChars-128 {
			if len(result.Tools) == 0 {
				return nil, fmt.Errorf("%w: this schema exceeds the output budget; request include_schema=false or increase the server output budget", ErrBadRequest)
			}
			break
		}
		result.Tools = candidate.Tools
	}

	result.Count = len(result.Tools)
	result.HasMore = req.Offset+len(result.Tools) < len(matched)
	result.NextOffset = nil
	if result.HasMore {
		next := req.Offset + len(result.Tools)
		result.NextOffset = &next
	}
	return result, nil
}

func newRow(tool catalog.ToolDef, includeSchema bool) ToolRow {
	description := searchindex.Describe(tool)
	row := ToolRow{
		Name:        tool.Name,
		Title:       tool.Title,
		Description: tool.Description,
		Annotations: tool.Annotations(),
		Meta: Meta{
			DisplayName: description.DisplayName,
			Access:      description.Access,
			CallVia:     description.CallVia,
		},
	}
	if includeSchema {
		row.InputSchema = tool.Schema()
	}
	return row
}

// SearchJSON runs Search and renders the compact JSON payload returned to the
// model.
func SearchJSON(cat *catalog.Catalog, user reqctx.RequestUser, req SearchRequest, maxChars int) (string, error) {
	result, err := Search(cat, user, req, maxChars)
	if err != nil {
		return "", err
	}
	return marshalCompact(result)
}

func marshalCompact(value any) (string, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func compactJSONSize(value any) int {
	rendered, err := marshalCompact(value)
	if err != nil {
		return maxQueryRunes * maxQueryRunes
	}
	return utf8.RuneCountInString(rendered)
}

// Dispatch executes one native tool through the read or write router.
//
// The target must be a classified catalog tool with a registered handler; a
// write target additionally needs the write scope. All routing failures are
// RoutingErrors so the server can expose code and next_action, except scope
// denials which are PermissionDeniedErrors.
func Dispatch(ctx context.Context, cat *catalog.Catalog, user reqctx.RequestUser, toolName string, args map[string]any, read bool) (any, error) {
	target, ok := cat.Resolve(toolName)
	if ok {
		toolName = target.Name
	}
	if !ok || target.Name == catalog.HealthToolName {
		domain := usage.ServiceDomains[catalog.ServiceOf(toolName)]
		hint := ""
		if domain != "" {
			hint = fmt.Sprintf("This service belongs to /mcp/%s. ", domain)
		}
		return nil, usage.NewRoutingError(
			"Unknown or invalid router target; never route health/search/router tools.",
			hint+"Use tools_search in the exposed service connector, choose an exact returned service tool, inspect its schema, then correct once. If unavailable stop.")
	}
	if target.Handler == nil {
		return nil, usage.NewRoutingError("Unclassified or unavailable target.", "Stop and report the unavailable tool.")
	}
	if !target.ReadOnly && !user.HasScope(reqctx.ScopeWrite) {
		return nil, &reqctx.PermissionDeniedError{Detail: "The current access key scopes do not permit calling this tool."}
	}
	if target.ReadOnly != read {
		correct := catalog.WriteToolName
		if target.ReadOnly {
			// The caller used service_write for a read-only tool.
			correct = catalog.ReadToolName
		}
		return nil, usage.NewRoutingErrorCode(
			"Wrong read/write router.",
			fmt.Sprintf("Use %s with the same exact tool_name and schema-matching arguments; do not repeat this wrong router.", correct),
			usage.CodeWrongRouter)
	}
	return target.Handler(ctx, args)
}

// ServiceRead dispatches a read-only tool.
func ServiceRead(ctx context.Context, cat *catalog.Catalog, user reqctx.RequestUser, toolName string, args map[string]any) (any, error) {
	return Dispatch(ctx, cat, user, toolName, args, true)
}

// ServiceWrite dispatches a write tool.
func ServiceWrite(ctx context.Context, cat *catalog.Catalog, user reqctx.RequestUser, toolName string, args map[string]any) (any, error) {
	return Dispatch(ctx, cat, user, toolName, args, false)
}

// CheckDirectCall reports the compact-mode refusal for a native tool call.
// It returns nil when the tool may be called directly in compact mode.
func CheckDirectCall(name string) error {
	if catalog.IsCompactName(name) {
		return nil
	}
	return usage.NewRoutingErrorCode(
		"Native service names are not directly exposed in compact mode.",
		"Call tools_search for this service, inspect the returned exact name/schema, then service_read or service_write. Do not repeat this direct call.",
		usage.CodeCompactRouting)
}
