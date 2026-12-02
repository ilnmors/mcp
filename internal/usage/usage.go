// Package usage renders the short model-visible entry instructions and the
// routing errors shared by every domain endpoint.
package usage

import (
	"errors"
	"strings"
)

// DomainServices summarises the services mounted under each MCP domain.
var DomainServices = map[string]string{
	"pim":       "OxiCloud=calendars/contacts/files; Kaneo=TODO/Kanban workspaces/projects/columns/tasks",
	"knowledge": "Outline=wiki; BookStack=books/pages; Linkding=bookmarks; Immich=photos/albums; Readur=OCR documents/labels",
	"home":      "Sure=finance; Tandoor=recipes/meals/shopping; Mastodon=social posts",
	"ops":       "Forgejo=Git/issues/releases; Prometheus=metrics; Loki=logs (admin only)",
}

// ServiceDomains maps every known service to the MCP domain that exposes it.
var ServiceDomains = map[string]string{
	"oxicloud": "pim", "kaneo": "pim",
	"outline": "knowledge", "bookstack": "knowledge", "linkding": "knowledge",
	"immich": "knowledge", "readur": "knowledge",
	"sure": "home", "tandoor": "home", "mastodon": "home",
	"forgejo": "ops", "prometheus": "ops", "loki": "ops",
}

// Routing error codes reported to the model so it can correct once.
const (
	CodeInvalidTool    = "invalid_tool"
	CodeWrongRouter    = "wrong_router"
	CodeCompactRouting = "compact_routing"
)

// ErrRouting is the sentinel wrapped by RoutingError.
var ErrRouting = errors.New("invalid tool route")

// RoutingError explains why a router call failed and what the model should do
// next. Detail is the message; NextAction is model guidance; Code is the
// machine-readable reason.
type RoutingError struct {
	Detail     string
	NextAction string
	Code       string
}

// Error implements error.
func (e *RoutingError) Error() string { return e.Detail }

// Unwrap allows errors.Is(err, ErrRouting).
func (e *RoutingError) Unwrap() error { return ErrRouting }

// NewRoutingError returns a RoutingError with the default invalid_tool code.
func NewRoutingError(detail, nextAction string) *RoutingError {
	return &RoutingError{Detail: detail, NextAction: nextAction, Code: CodeInvalidTool}
}

// NewRoutingErrorCode returns a RoutingError with an explicit code. An empty
// code falls back to invalid_tool.
func NewRoutingErrorCode(detail, nextAction, code string) *RoutingError {
	if code == "" {
		code = CodeInvalidTool
	}
	return &RoutingError{Detail: detail, NextAction: nextAction, Code: code}
}

// Instructions returns the entry instructions for one domain endpoint.
//
// compact selects the discovery-router wording used when only the
// tools_search/service_read/service_write catalog is exposed.
func Instructions(domain string, compact bool) string {
	route := "Use only the tools exposed by this server and their argument schemas. "
	if compact {
		route = "Call tools_search(query=service), then search one exact returned name for its argument schema. " +
			"Call service_read or service_write with that tool_name and arguments. " +
			"Native names are router targets, not directly exposed functions. "
	}
	domainMap := DomainServices[domain]
	if domainMap == "" {
		domainMap = domain
	}

	var b strings.Builder
	b.WriteString("Homelab ")
	b.WriteString(strings.ToUpper(domain))
	b.WriteString(" usage. ERROR CONTRACT: a result with terminal=true ends tool use for this task. Make NO further tool calls, including search/health/file/chat tools; give a final answer explaining the blocker. ")
	b.WriteString("Domain map: ")
	b.WriteString(domainMap)
	b.WriteString(". Discover actual availability. ")
	b.WriteString(route)
	b.WriteString("Use client-exposed prefixes verbatim. If only search_tools/call_tool are available, discover this server's wrappers there first. ")
	b.WriteString("Never invent tools, substitute notes/chat search, or use display_file to invoke MCP. If no connector tools are available, report the missing connection and stop. ")
	b.WriteString("For zero matches, broaden once to the service name; if still empty, report unsupported/unavailable. ")
	b.WriteString("For argument errors, inspect the exact schema and correct once. Never repeat an unchanged failing call. Stop on auth/permission errors; verify state before retrying an uncertain write. ")
	b.WriteString("Search accepts singular/plural and Korean action words. service_counts is the full visible inventory; filtered matches are not all capabilities. Use access=write for write tools. ")
	b.WriteString("Continue lists only with returned next_offset/next_cursor while has_more. Writes require user intent. Health success is not proof all tools work. ")
	b.WriteString("Files: any service may offer transfers; discover <service>_<resource>_transfer_info_get (e.g. oxicloud_file_transfer_info_get; Open WebUI attachments use the OxiCloud File Transfer toolkit). Never paste file base64 into chat. ")
	b.WriteString("Finish with a concise user-visible result or a specific blocker, in the user's language.")
	return b.String()
}
