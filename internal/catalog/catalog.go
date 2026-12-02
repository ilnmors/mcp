// Package catalog holds tool metadata and annotations, the ordered per-domain
// tool catalog, and the compact-catalog filtering rules.
//
// It replaces the FastMCP tool manager used by the Python service adapters:
// adapters register a ToolDef instead of decorating a function, and the
// discovery routers read the same metadata.
package catalog

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
)

// Names of the always-exposed router tools.
const (
	HealthToolName = "mcp_health_check"
	SearchToolName = "tools_search"
	ReadToolName   = "service_read"
	WriteToolName  = "service_write"
)

// AccessRead and AccessWrite are the values reported by Access.
const (
	AccessRead  = reqctx.ScopeRead
	AccessWrite = reqctx.ScopeWrite
)

var compactNames = map[string]struct{}{
	HealthToolName: {},
	SearchToolName: {},
	ReadToolName:   {},
	WriteToolName:  {},
}

// IsCompactName reports whether name stays visible in a compact catalog.
func IsCompactName(name string) bool {
	_, ok := compactNames[name]
	return ok
}

// CompactNames returns the always-exposed names in ascending order.
func CompactNames() []string {
	return reqctx.NewStringSet(HealthToolName, SearchToolName, ReadToolName, WriteToolName).Sorted()
}

// ToolAnnotations mirrors mcp.types.ToolAnnotations with non-pointer hints:
// a tool is either read-only or not, and the remaining hints describe it.
type ToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

// HandlerFunc executes one native tool for a request.
type HandlerFunc func(ctx context.Context, args map[string]any) (any, error)

// ToolDef is the metadata and handler of one native tool.
//
// InputSchema is the JSON Schema advertised to callers; an empty schema is
// reported as an empty object. ReadOnly drives scope enforcement and the
// tools_search access filter.
type ToolDef struct {
	Name        string
	Title       string
	Description string
	InputSchema json.RawMessage
	ReadOnly    bool
	Destructive bool
	Idempotent  bool
	OpenWorld   bool
	Service     string
	Handler     HandlerFunc
}

// Access returns "read" for read-only tools and "write" otherwise.
func (t ToolDef) Access() string {
	if t.ReadOnly {
		return AccessRead
	}
	return AccessWrite
}

// Annotations returns the MCP annotation hints of the tool.
func (t ToolDef) Annotations() ToolAnnotations {
	return ToolAnnotations{
		ReadOnlyHint:    t.ReadOnly,
		DestructiveHint: t.Destructive,
		IdempotentHint:  t.Idempotent,
		OpenWorldHint:   t.OpenWorld,
	}
}

// ServiceName returns the explicit service or the name prefix before the
// first underscore.
func (t ToolDef) ServiceName() string {
	if t.Service != "" {
		return t.Service
	}
	return ServiceOf(t.Name)
}

// Schema returns InputSchema, or an empty object when none was declared.
func (t ToolDef) Schema() json.RawMessage {
	if len(t.InputSchema) == 0 {
		return json.RawMessage(`{}`)
	}
	return t.InputSchema
}

// ServiceOf returns the service prefix of a tool name.
func ServiceOf(toolName string) string {
	if i := strings.IndexByte(toolName, '_'); i >= 0 {
		return toolName[:i]
	}
	return toolName
}

// Catalog is an ordered, name-unique set of tools for one domain endpoint.
type Catalog struct {
	tools  []ToolDef
	byName map[string]int
}

// NewCatalog builds a catalog, dropping empty and duplicate names and filling
// a missing Service from the tool name.
func NewCatalog(tools ...ToolDef) *Catalog {
	c := &Catalog{byName: make(map[string]int, len(tools))}
	for _, tool := range tools {
		tool.Name = strings.TrimSpace(tool.Name)
		if tool.Name == "" {
			continue
		}
		if _, exists := c.byName[tool.Name]; exists {
			continue
		}
		if tool.Service == "" {
			tool.Service = ServiceOf(tool.Name)
		}
		c.byName[tool.Name] = len(c.tools)
		c.tools = append(c.tools, tool)
	}
	return c
}

// Len returns the number of tools.
func (c *Catalog) Len() int {
	if c == nil {
		return 0
	}
	return len(c.tools)
}

// List returns a copy of the tools in registration order.
func (c *Catalog) List() []ToolDef {
	if c == nil {
		return nil
	}
	out := make([]ToolDef, len(c.tools))
	copy(out, c.tools)
	return out
}

// Names returns the tool names in registration order.
func (c *Catalog) Names() []string {
	if c == nil {
		return nil
	}
	out := make([]string, len(c.tools))
	for i, tool := range c.tools {
		out[i] = tool.Name
	}
	return out
}

// Get returns the tool with the exact name.
func (c *Catalog) Get(name string) (ToolDef, bool) {
	if c == nil {
		return ToolDef{}, false
	}
	if i, ok := c.byName[name]; ok {
		return c.tools[i], true
	}
	return ToolDef{}, false
}

// Resolve returns the tool whose name matches case-insensitively, mirroring
// search_index.resolve_name.
func (c *Catalog) Resolve(name string) (ToolDef, bool) {
	if c == nil {
		return ToolDef{}, false
	}
	folded := strings.ToLower(strings.TrimSpace(name))
	for _, tool := range c.tools {
		if strings.ToLower(tool.Name) == folded {
			return tool, true
		}
	}
	return ToolDef{}, false
}

// Filter returns a new catalog of the tools for which keep returns true.
func (c *Catalog) Filter(keep func(ToolDef) bool) *Catalog {
	out := make([]ToolDef, 0, c.Len())
	for _, tool := range c.List() {
		if keep(tool) {
			out = append(out, tool)
		}
	}
	return NewCatalog(out...)
}

// Compact returns the catalog visible in compact mode: only the router and
// health tools stay exposed.
func (c *Catalog) Compact() *Catalog {
	return c.Filter(func(tool ToolDef) bool { return IsCompactName(tool.Name) })
}

// AllowedForScopes reports whether the credential behind scopes may call tool.
// Write scopes may call everything classified; read-only credentials may call
// only tools explicitly annotated read-only.
func AllowedForScopes(scopes reqctx.StringSet, tool ToolDef) bool {
	return scopes.Has(reqctx.ScopeWrite) || tool.ReadOnly
}

// Visible returns the tools callable with scopes.
func (c *Catalog) Visible(scopes reqctx.StringSet) []ToolDef {
	out := make([]ToolDef, 0, c.Len())
	for _, tool := range c.List() {
		if AllowedForScopes(scopes, tool) {
			out = append(out, tool)
		}
	}
	return out
}

// VisibleCatalog returns the catalog of tools callable with scopes.
func (c *Catalog) VisibleCatalog(scopes reqctx.StringSet) *Catalog {
	return c.Filter(func(tool ToolDef) bool { return AllowedForScopes(scopes, tool) })
}
