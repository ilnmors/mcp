package services

import (
	"context"
	"encoding/base64"
	"fmt"
	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/limits"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var _ ServiceRegistrar = RegisterKaneo

// RegisterKaneo registers the per-user Kaneo adapter for /mcp/pim.
func RegisterKaneo(cat *catalog.Catalog, cfg *config.AppConfig, creds store.CredentialStore, client *http.Client) *catalog.Catalog {
	RegisterCredentialSpec("kaneo", "Kaneo", "api_key")
	if ServiceBaseURL(cfg, "kaneo") == "" || !HasAnyUserFor(cfg, creds, "kaneo", "api_key") {
		return cat
	}
	adapter := &kaneoAdapter{cfg: cfg, creds: creds, client: client}
	var definitions []catalog.ToolDef
	add := func(name, description string, read, destructive, idempotent bool, schema map[string]any) {
		properties := schema["properties"].(map[string]any)
		required := []string{}
		for _, v := range schema["required"].([]any) {
			required = append(required, v.(string))
		}
		definitions = append(definitions, Tool(name, description, read, destructive, idempotent, true, SchemaObject(required, properties), func(ctx context.Context, args map[string]any) (any, error) {
			auth, err := ResolveUserCreds(ctx, cfg, creds, "kaneo")
			if err != nil {
				return nil, err
			}
			result, err := adapter.call(ctx, name, args, auth)
			if err != nil {
				return kaneoErrorPrefix(name) + ": " + limits.SanitizeError(err, CredValue(auth, "api_key")), nil
			}
			return result, nil
		}))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"offset":{"type":"integer","default":0},"limit":{"type":"integer","default":50}},"required":[]}`))
		add("kaneo_workspaces_list", "List Kaneo workspaces visible to the logged-in user (bounded local page; no backend paging).", true, false, false, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"workspace_id":{"type":"string","default":""},"offset":{"type":"integer","default":0},"limit":{"type":"integer","default":50}},"required":[]}`))
		add("kaneo_projects_list", "List Kaneo projects visible to the logged-in user (bounded local page; no backend paging).", true, false, false, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"project_id":{"type":"string"}},"required":["project_id"]}`))
		add("kaneo_board_columns_list", "Discover this project's real board columns and reserved planned/archived statuses before filtering tasks.", true, false, false, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"project_id":{"type":"string"},"status":{"type":"string","default":""},"limit":{"type":"integer","default":50},"offset":{"type":"integer","default":0},"cursor":{"type":"string","default":""}},"required":["project_id"]}`))
		add("kaneo_tasks_list", "Page through project tasks; status accepts a discovered column ID/name/slug. Reuse the same project/filter with next_cursor.", true, false, false, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"task_id":{"type":"string"}},"required":["task_id"]}`))
		add("kaneo_task_get", "Get details for a single Kaneo task visible to the logged-in user (read-only).", true, false, false, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"name":{"type":"string"},"slug":{"type":"string","default":""},"workspace_id":{"type":"string","default":""},"icon":{"type":"string","default":""}},"required":["name"]}`))
		add("kaneo_project_create", "Create a Kaneo project in a workspace and return its ID and slug.", false, false, false, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"project_id":{"type":"string"},"name":{"type":["string","null"],"default":null},"slug":{"type":["string","null"],"default":null},"icon":{"type":["string","null"],"default":null},"description":{"type":["string","null"],"default":null},"is_public":{"type":["boolean","null"],"default":null}},"required":["project_id"]}`))
		add("kaneo_project_update", "Update project fields, merging them over the current project before a full PUT.", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"project_id":{"type":"string"}},"required":["project_id"]}`))
		add("kaneo_project_delete", "Permanently delete a Kaneo project and everything in it.", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"project_id":{"type":"string"},"title":{"type":"string"},"description":{"type":"string","default":""},"status":{"type":"string","default":""},"priority":{"type":"string","default":""},"due_date":{"type":"string","default":""},"assignee_id":{"type":"string","default":""}},"required":["project_id","title"]}`))
		add("kaneo_task_create", "Create a Kaneo task in a project and return its ID, status and assignee.", false, false, false, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"task_id":{"type":"string"},"title":{"type":["string","null"],"default":null},"description":{"type":["string","null"],"default":null},"priority":{"type":["string","null"],"default":null}},"required":["task_id"]}`))
		add("kaneo_task_update", "Update selected task fields with a partial PATCH; omitted fields are preserved.", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"task_id":{"type":"string"},"status":{"type":"string","default":""},"project_id":{"type":"string","default":""}},"required":["task_id"]}`))
		add("kaneo_task_move", "Move a task to a column in the same project, or to another project with the move endpoint.", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"task_id":{"type":"string"},"assignee_id":{"type":"string","default":""}},"required":["task_id"]}`))
		add("kaneo_task_assign", "Assign a task to a workspace member, or unassign it when assignee_id is empty.", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"task_id":{"type":"string"},"due_date":{"type":"string","default":""}},"required":["task_id"]}`))
		add("kaneo_task_due_date_set", "Set a task due date, or clear it when due_date is empty.", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"task_id":{"type":"string"}},"required":["task_id"]}`))
		add("kaneo_task_delete", "Permanently delete a Kaneo task and its comments, labels and time entries.", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"task_id":{"type":"string"},"offset":{"type":"integer","default":0},"limit":{"type":"integer","default":50}},"required":["task_id"]}`))
		add("kaneo_comments_list", "List a Kaneo task's comments, oldest first, with author names (bounded local page; no backend paging).", true, false, false, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"task_id":{"type":"string"},"content":{"type":"string"}},"required":["task_id","content"]}`))
		add("kaneo_comment_create", "Add a comment to a Kaneo task (max 10000 characters) and return its ID.", false, false, false, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"comment_id":{"type":"string"},"content":{"type":"string"}},"required":["comment_id","content"]}`))
		add("kaneo_comment_update", "Edit a Kaneo comment's content; only the comment's author may edit it.", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"comment_id":{"type":"string"}},"required":["comment_id"]}`))
		add("kaneo_comment_delete", "Delete a Kaneo comment; only the comment's author may delete it.", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"workspace_id":{"type":"string","default":""},"offset":{"type":"integer","default":0},"limit":{"type":"integer","default":50}},"required":[]}`))
		add("kaneo_labels_list", "List a workspace's Kaneo labels with their optional task attachment (bounded local page; no backend paging).", true, false, false, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"name":{"type":"string"},"color":{"type":"string"},"workspace_id":{"type":"string","default":""},"task_id":{"type":"string","default":""}},"required":["name","color"]}`))
		add("kaneo_label_create", "Create a Kaneo label in a workspace (name and color required), optionally attached to one task.", false, false, false, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"label_id":{"type":"string"},"name":{"type":["string","null"],"default":null},"color":{"type":["string","null"],"default":null}},"required":["label_id"]}`))
		add("kaneo_label_update", "Update a label's name and/or color, merging them over the current label before a full PUT.", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"label_id":{"type":"string"}},"required":["label_id"]}`))
		add("kaneo_label_delete", "Delete a Kaneo label; a large workspace cascade may need the same request repeated (pending_deletion).", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"label_id":{"type":"string"},"task_id":{"type":"string"}},"required":["label_id","task_id"]}`))
		add("kaneo_task_label_assign", "Attach an existing Kaneo label to a task; both must belong to the same workspace.", false, true, true, schema.(map[string]any))
	}
	{
		schema, _ := DecodeJSON([]byte(`{"properties":{"label_id":{"type":"string"}},"required":["label_id"]}`))
		add("kaneo_task_label_remove", "Detach a Kaneo label from the task it is currently attached to.", false, true, true, schema.(map[string]any))
	}
	return AppendTools(cat, definitions...)
}

type kaneoAdapter struct {
	cfg    *config.AppConfig
	creds  store.CredentialStore
	client *http.Client
}

func kaneoErrorPrefix(name string) string {
	prefixes := map[string]string{"workspaces_list": "querying Kaneo workspaces", "projects_list": "querying Kaneo projects", "board_columns_list": "reading Kaneo columns", "tasks_list": "querying Kaneo tasks", "task_get": "reading Kaneo task", "project_create": "creating Kaneo project", "project_update": "updating Kaneo project", "project_delete": "deleting Kaneo project", "task_create": "creating Kaneo task", "task_update": "updating Kaneo task", "task_move": "moving Kaneo task", "task_assign": "assigning Kaneo task", "task_due_date_set": "setting Kaneo task due date", "task_delete": "deleting Kaneo task", "comments_list": "querying Kaneo comments", "comment_create": "creating Kaneo comment", "comment_update": "updating Kaneo comment", "comment_delete": "deleting Kaneo comment", "labels_list": "querying Kaneo labels", "label_create": "creating Kaneo label", "label_update": "updating Kaneo label", "label_delete": "deleting Kaneo label", "task_label_assign": "assigning Kaneo task label", "task_label_remove": "removing Kaneo task label"}
	return "Error " + prefixes[strings.TrimPrefix(name, "kaneo_")]
}
func (k *kaneoAdapter) request(ctx context.Context, key, method, path string, q url.Values, body any, write bool, action string, allowed ...int) (any, *HTTPResponse, error) {
	r, e := DoRequest(ctx, k.cfg, k.client, RequestOptions{Method: method, BaseURL: ServiceBaseURL(k.cfg, "kaneo"), Path: path, Query: q, Headers: http.Header{"Authorization": {"Bearer " + key}, "X-Api-Key": {key}}, JSONBody: body, NoRedirect: write})
	if e != nil {
		return nil, nil, e
	}
	if write {
		switch r.StatusCode {
		case 301, 302, 303, 307, 308:
			return nil, r, NewValueError("Refused: upstream redirected with HTTP %d; writes never follow redirects.", r.StatusCode)
		case 412:
			return nil, r, NewValueError("Refused: %s precondition failed (HTTP 412).", action)
		case 409:
			return nil, r, NewValueError("Refused: %s conflicted with the current server state (HTTP 409).", action)
		}
		if len(allowed) == 0 {
			allowed = []int{200, 204}
		}
		found := false
		for _, v := range allowed {
			found = found || v == r.StatusCode
		}
		if !found {
			if e = r.EnsureSuccess(); e != nil {
				return nil, r, e
			}
			return nil, r, NewValueError("Unexpected HTTP %d while trying to %s.", r.StatusCode, action)
		}
	} else if e = r.EnsureSuccess(); e != nil {
		return nil, r, e
	}
	if r.StatusCode == 204 || len(r.Body) == 0 {
		return nil, r, nil
	}
	v, e := r.JSON()
	return v, r, e
}
func kaneoLine(value, field string, limit int, required bool) (string, error) {
	v := strings.TrimSpace(value)
	if required && v == "" {
		return "", NewValueError("%s is required.", field)
	}
	if RuneLen(v) > limit {
		return "", NewValueError("%s exceeds %d characters.", field, limit)
	}
	for _, c := range v {
		if c < 32 || c == 127 {
			return "", NewValueError("%s contains forbidden control characters.", field)
		}
	}
	return v, nil
}
func kaneoDescription(v, field string, limit int) (string, error) {
	if RuneLen(v) > limit {
		return "", NewValueError("%s exceeds %d characters.", field, limit)
	}
	v = strings.ReplaceAll(strings.ReplaceAll(v, "\r\n", "\n"), "\r", "\n")
	for _, c := range v {
		if c < 32 && c != '\n' && c != '\t' {
			return "", NewValueError("%s contains binary control characters.", field)
		}
	}
	return v, nil
}
func kaneoPriority(v string) (string, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		v = "no-priority"
	}
	switch v {
	case "no-priority", "low", "medium", "high", "urgent":
		return v, nil
	}
	return "", NewValueError("priority must be one of: high, low, medium, no-priority, urgent.")
}
func kaneoDate(v string) (string, error) {
	v, e := kaneoLine(v, "due_date", 64, true)
	if e != nil {
		return "", e
	}
	for _, layout := range []string{time.DateOnly, time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04", "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999"} {
		if _, e := time.Parse(layout, v); e == nil {
			return v, nil
		}
	}
	return "", NewValueError("due_date must be an ISO-8601 date or datetime.")
}
func kaneoObject(v any) map[string]any { m, _ := ObjectValue(v); return m }
func kaneoRows(v any) []any            { r, _ := ArrayValue(v); return r }
func kaneoPick(v any, keys ...string) map[string]any {
	m := kaneoObject(v)
	if m == nil {
		return map[string]any{"result": v}
	}
	o := map[string]any{}
	for _, s := range keys {
		o[s] = m[s]
	}
	return o
}
func kaneoTask(v any) map[string]any {
	m := kaneoObject(v)
	if t := kaneoObject(m["task"]); t != nil {
		m = t
		v = t
	}
	o := kaneoPick(v, "id", "projectId", "number", "title", "status", "priority", "dueDate", "assigneeId")
	if m != nil {
		o["assigneeId"] = FirstTruthy(m["userId"], m["assigneeId"])
	}
	return o
}
func kaneoLabel(v any) map[string]any {
	return kaneoPick(v, "id", "name", "color", "taskId", "workspaceId", "pendingDeletion")
}
func kaneoProject(v any, ws string) map[string]any {
	o := kaneoPick(v, "id", "name", "slug", "workspaceId", "description", "isPublic")
	if _, ok := o["result"]; !ok {
		o["workspaceId"] = FirstTruthy(o["workspaceId"], kaneoNullable(ws))
	}
	return o
}
func kaneoComment(v any) map[string]any {
	o := kaneoPick(v, "id", "taskId", "userId", "content", "createdAt", "updatedAt")
	if m := kaneoObject(v); m != nil {
		o["author"] = nil
		if u := kaneoObject(m["user"]); len(u) > 0 {
			o["author"] = kaneoPick(u, "name", "image")
		}
	}
	return o
}
func kaneoNullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func kaneoBoard(v any) any {
	if m := kaneoObject(v); m != nil {
		switch m["data"].(type) {
		case map[string]any, []any:
			return m["data"]
		}
	}
	return v
}
func kaneoColumns(v any) []any {
	o := []any{}
	for _, raw := range kaneoRows(kaneoObject(kaneoBoard(v))["columns"]) {
		m := kaneoObject(raw)
		if m == nil {
			continue
		}
		slug := strings.TrimSpace(PyString(FirstTruthy(m["slug"], m["id"], "")))
		if slug == "" {
			continue
		}
		o = append(o, map[string]any{"id": FirstTruthy(m["id"], slug), "slug": slug, "name": FirstTruthy(m["name"], slug), "position": m["position"], "icon": m["icon"], "color": m["color"], "is_final": m["isFinal"], "virtual": false})
	}
	return o
}
func kaneoVirtual() []any {
	return []any{map[string]any{"id": "planned", "slug": "planned", "name": "Planned", "position": nil, "virtual": true}, map[string]any{"id": "archived", "slug": "archived", "name": "Archived", "position": nil, "virtual": true}}
}
func kaneoNormalize(v any) []any {
	v = kaneoBoard(v)
	raw := kaneoRows(v)
	m := kaneoObject(v)
	add := func(tasks any, status any) {
		for _, r := range kaneoRows(tasks) {
			if t := kaneoObject(r); t != nil {
				copy := map[string]any{}
				for key, val := range t {
					copy[key] = val
				}
				if !Truthy(copy["status"]) {
					copy["status"] = status
				}
				raw = append(raw, copy)
			}
		}
	}
	if m != nil {
		if cols, ok := ArrayValue(m["columns"]); ok {
			for _, c := range cols {
				col := kaneoObject(c)
				add(col["tasks"], FirstTruthy(col["slug"], col["name"], col["id"]))
			}
		} else {
			add(m["tasks"], nil)
		}
		add(m["archivedTasks"], "archived")
		add(m["plannedTasks"], "planned")
	}
	out := []any{}
	for _, v := range raw {
		if t := kaneoObject(v); t != nil {
			o := kaneoPick(t, "id", "number", "title", "status", "priority", "dueDate", "assigneeId")
			o["assigneeId"] = FirstTruthy(t["assigneeId"], t["userId"])
			out = append(out, o)
		}
	}
	return out
}
func (k *kaneoAdapter) columns(ctx context.Context, key, pid string) ([]any, error) {
	r, e := DoRequest(ctx, k.cfg, k.client, RequestOptions{BaseURL: ServiceBaseURL(k.cfg, "kaneo"), Path: "/api/column/" + url.PathEscape(pid), Headers: http.Header{"Authorization": {"Bearer " + key}, "X-Api-Key": {key}}})
	if e != nil {
		return nil, e
	}
	if r.StatusCode == 404 || r.StatusCode == 405 {
		v, _, e := k.request(ctx, key, "GET", "/api/task/tasks/"+url.PathEscape(pid), url.Values{"page": {"1"}, "limit": {"1"}}, nil, false, "")
		return kaneoColumns(v), e
	}
	if e = r.EnsureSuccess(); e != nil {
		return nil, e
	}
	v, e := r.JSON()
	if e != nil {
		return nil, e
	}
	v = kaneoBoard(v)
	if _, ok := ArrayValue(v); ok {
		v = map[string]any{"columns": v}
	}
	return kaneoColumns(v), nil
}
func kaneoCursor(cursor string) (int, error) {
	s := strings.TrimSpace(cursor)
	if s == "" {
		return 0, NewValueError("cursor is empty")
	}
	if len(s) > 64 {
		return 0, NewValueError("cursor is too long")
	}
	raw, e := base64.URLEncoding.DecodeString(s + strings.Repeat("=", (4-len(s)%4)%4))
	if e != nil || !regexp.MustCompile(`^o:[0-9]{1,7}$`).Match(raw) {
		return 0, NewValueError("cursor is not a valid continuation token")
	}
	n, _ := strconv.Atoi(string(raw[2:]))
	if n > 1000000 {
		return 0, NewValueError("cursor offset is out of range")
	}
	return n, nil
}
func kaneoPage(rows []any, offset, limit int, key string, extra map[string]any) map[string]any {
	start := min(offset, len(rows))
	page := rows[start:min(start+limit, len(rows))]
	more := offset+len(page) < len(rows)
	var next any
	if more {
		next = offset + len(page)
	}
	o := map[string]any{"count": len(page), "total": len(rows), "offset": offset, "limit": limit, "has_more": more, "next_offset": next, key: page}
	for k, v := range extra {
		o[k] = v
	}
	return o
}

func (k *kaneoAdapter) call(ctx context.Context, name string, a map[string]any, auth map[string]string) (any, error) {
	key := auth["api_key"]
	suffix := strings.TrimPrefix(name, "kaneo_")
	var err error
	str := func(field string) string {
		if err != nil {
			return ""
		}
		var v string
		v, err = StringArg(a, field, "")
		return v
	}
	line := func(field string, n int, required bool) string {
		v := str(field)
		if err != nil {
			return ""
		}
		v, err = kaneoLine(v, field, n, required)
		return v
	}
	desc := func(field string, n int) string {
		v := str(field)
		if err != nil {
			return ""
		}
		v, err = kaneoDescription(v, field, n)
		return v
	}
	intarg := func(field string, d int) int {
		if err != nil {
			return d
		}
		var n int
		n, err = IntArg(a, field, d)
		return n
	}
	present := func(field string) bool { _, ok := ArgPresent(a, field); return ok }
	read := func(path string, q url.Values) (any, error) {
		if err != nil {
			return nil, err
		}
		readOnly := strings.HasSuffix(suffix, "_list") || suffix == "task_get"
		if readOnly {
			v, _, e := k.request(ctx, key, "GET", path, q, nil, false, "")
			return v, e
		}
		r, e := DoRequest(ctx, k.cfg, k.client, RequestOptions{BaseURL: ServiceBaseURL(k.cfg, "kaneo"), Path: path, Query: q, Headers: http.Header{"Authorization": {"Bearer " + key}, "X-Api-Key": {key}}, NoRedirect: true})
		if e != nil {
			return nil, e
		}
		if e = r.EnsureSuccess(); e != nil {
			return nil, e
		}
		if r.StatusCode >= 300 && r.StatusCode < 400 {
			return nil, &HTTPStatusError{StatusCode: r.StatusCode, URL: r.URL}
		}
		if r.StatusCode == 204 || len(r.Body) == 0 {
			return nil, nil
		}
		return r.JSON()
	}
	write := func(method, path, action string, body any) (any, error) {
		if err != nil {
			return nil, err
		}
		v, _, e := k.request(ctx, key, method, path, nil, body, true, action)
		if !Truthy(v) {
			v = map[string]any{}
		}
		return v, e
	}
	workspace := func() (string, error) {
		requested := str("workspace_id")
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(requested) != "" {
			return kaneoLine(requested, "workspace_id", 128, true)
		}
		if def := CredValue(auth, "workspace_id"); def != "" {
			return def, nil
		}
		v, e := read("/api/workspace", nil)
		if e != nil {
			return "", e
		}
		rows := kaneoRows(v)
		if m := kaneoObject(v); m != nil {
			rows = kaneoRows(m["data"])
		}
		for _, raw := range rows {
			if m := kaneoObject(raw); m != nil && Truthy(m["id"]) {
				return PyString(m["id"]), nil
			}
		}
		return "", NewValueError("workspace_id is required; no workspace could be discovered.")
	}
	finish := func(v any, e error) (any, error) {
		if e != nil {
			return nil, e
		}
		return FormatJSON(v, MaxChars(k.cfg)), nil
	}
	switch suffix {
	case "workspaces_list", "projects_list", "comments_list", "labels_list":
		offset := max(0, min(intarg("offset", 0), 1000))
		size := max(1, min(intarg("limit", 50), 100))
		if err != nil {
			return nil, err
		}
		rows := []any{}
		extra := map[string]any{}
		rowKey := ""
		var v any
		var e error
		switch suffix {
		case "workspaces_list":
			rowKey = "workspaces"
			v, e = read("/api/workspace", nil)
			if e != nil {
				return nil, e
			}
			if m := kaneoObject(v); m != nil {
				v = m["data"]
			}
			raw := kaneoRows(v)
			for _, r := range raw[:min(500, len(raw))] {
				if kaneoObject(r) != nil {
					rows = append(rows, kaneoPick(r, "id", "name", "slug"))
				}
			}
		case "projects_list":
			rowKey = "projects"
			ws := strings.TrimSpace(str("workspace_id"))
			if ws == "" {
				ws = CredValue(auth, "workspace_id")
			}
			if err != nil {
				return nil, err
			}
			if ws == "" {
				raw, r, e := k.request(ctx, key, "GET", "/api/workspace", nil, nil, false, "")
				if e == nil && r.StatusCode == 200 && len(kaneoRows(raw)) > 0 {
					wr := kaneoRows(raw)
					for _, w := range wr[:min(10, len(wr))] {
						m := kaneoObject(w)
						if m == nil || !Truthy(m["id"]) {
							continue
						}
						p, e := read("/api/project", url.Values{"workspaceId": {PyString(m["id"])}})
						if e != nil {
							return nil, e
						}
						for _, r := range kaneoRows(p) {
							if kaneoObject(r) == nil {
								continue
							}
							pr := kaneoPick(r, "id", "name", "slug")
							pr["workspaceId"] = m["id"]
							pr["workspaceName"] = m["name"]
							rows = append(rows, pr)
						}
					}
					extra["workspaces_queried"] = min(10, len(wr))
					return finish(kaneoPage(rows[:min(500, len(rows))], offset, size, rowKey, extra), nil)
				}
				if e != nil && (r == nil || r.StatusCode == 200) {
					return nil, e
				}
			}
			q := url.Values{}
			if ws != "" {
				q.Set("workspaceId", ws)
			}
			v, e = read("/api/project", q)
			if e != nil {
				return nil, e
			}
			raw, ok := ArrayValue(v)
			if !ok {
				return finish(v, nil)
			}
			for _, r := range raw[:min(500, len(raw))] {
				if m := kaneoObject(r); m != nil {
					pr := kaneoPick(r, "id", "name", "slug")
					pr["workspaceId"] = FirstTruthy(m["workspaceId"], kaneoNullable(ws))
					rows = append(rows, pr)
				}
			}
		case "comments_list":
			rowKey = "comments"
			tid := line("task_id", 128, true)
			v, e = read("/api/comment/"+url.PathEscape(tid), nil)
			extra["task_id"] = tid
			if e != nil {
				return nil, e
			}
			for _, r := range kaneoRows(v) {
				if kaneoObject(r) != nil {
					rows = append(rows, kaneoComment(r))
				}
			}
			rows = rows[:min(500, len(rows))]
		case "labels_list":
			rowKey = "labels"
			ws, e := workspace()
			if e != nil {
				return nil, e
			}
			v, e = read("/api/label/workspace/"+url.PathEscape(ws), nil)
			if e != nil {
				return nil, e
			}
			extra["workspace_id"] = ws
			for _, r := range kaneoRows(v) {
				if kaneoObject(r) != nil {
					rows = append(rows, kaneoLabel(r))
				}
			}
			rows = rows[:min(500, len(rows))]
		}
		return finish(kaneoPage(rows, offset, size, rowKey, extra), nil)
	case "board_columns_list":
		pid := line("project_id", 128, true)
		if err != nil {
			return nil, err
		}
		cols, e := k.columns(ctx, key, pid)
		return finish(map[string]any{"project_id": pid, "count": len(cols), "columns": cols, "virtual_statuses": kaneoVirtual()}, e)
	case "tasks_list":
		pid := line("project_id", 128, true)
		cursor := str("cursor")
		start := 0
		if cursor != "" {
			start, err = kaneoCursor(cursor)
		} else {
			start = intarg("offset", 0)
		}
		if err != nil {
			return nil, err
		}
		if start < 0 || start > 1000000 {
			return nil, NewValueError("offset must be between 0 and 1000000")
		}
		size := max(1, min(intarg("limit", 50), 100))
		status := str("status")
		if err != nil {
			return nil, err
		}
		var selected map[string]any
		if strings.TrimSpace(status) != "" {
			cols, e := k.columns(ctx, key, pid)
			if e != nil {
				return nil, e
			}
			valid := []string{}
			for _, c := range append(cols, kaneoVirtual()...) {
				m := kaneoObject(c)
				valid = append(valid, fmt.Sprintf("%v (%v)", m["slug"], m["name"]))
				for _, field := range []string{"id", "slug", "name"} {
					if selected == nil && strings.EqualFold(strings.TrimSpace(status), PyString(m[field])) {
						selected = m
					}
				}
			}
			if selected == nil {
				return nil, NewValueError("unknown status '%s' for this project; valid statuses: %s", status, strings.Join(valid, ", "))
			}
		}
		rows := []any{}
		var total any
		more := false
		for index := 0; index < 2; index++ {
			q := url.Values{"page": {strconv.Itoa(start/size + index + 1)}, "limit": {strconv.Itoa(size)}}
			if selected != nil {
				q.Set("status", PyString(selected["slug"]))
			}
			v, e := read("/api/task/tasks/"+url.PathEscape(pid), q)
			if e != nil {
				return nil, e
			}
			tasks := kaneoNormalize(v)
			if selected != nil {
				filtered := []any{}
				for _, t := range tasks {
					m := kaneoObject(t)
					for _, field := range []string{"id", "slug", "name"} {
						if strings.EqualFold(PyString(FirstTruthy(m["status"], "")), PyString(FirstTruthy(selected[field], ""))) {
							filtered = append(filtered, t)
							break
						}
					}
				}
				tasks = filtered
			}
			if pagination := kaneoObject(kaneoObject(v)["pagination"]); pagination != nil {
				if n, ok := IntegralValue(pagination["total"]); ok {
					total = n
				}
			}
			within := 0
			if index == 0 {
				within = start % size
			}
			within = min(within, len(tasks))
			chunk := tasks[within:]
			rows = append(rows, chunk[:min(len(chunk), size-len(rows))]...)
			if total != nil {
				n, _ := IntValue(total)
				more = start+len(rows) < n
			} else {
				more = len(tasks) == size
			}
			if len(rows) == size || !more || len(tasks) == 0 {
				break
			}
		}
		var next, cursorNext, statusOut, statusValid any
		if more && len(rows) > 0 {
			next = start + len(rows)
			cursorNext = base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("o:%d", next)))
		}
		if selected != nil {
			statusOut = selected["slug"]
			statusValid = true
		}
		return finish(map[string]any{"project_id": pid, "status": statusOut, "status_valid": statusValid, "count": len(rows), "tasks": rows, "total": total, "offset": start, "limit": size, "has_more": more, "next_offset": next, "next_cursor": cursorNext}, nil)
	case "task_get":
		tid := strings.TrimSpace(str("task_id"))
		if err != nil {
			return nil, err
		}
		if tid == "" {
			return "Error: task_id is required.", nil
		}
		v, e := read("/api/task/"+url.PathEscape(tid), nil)
		return finish(v, e)
	case "project_create":
		pname := line("name", 200, true)
		slug := line("slug", 64, false)
		if slug == "" {
			slug = strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(pname), "-"), "-")
			if len(slug) > 48 {
				slug = slug[:48]
			}
			if slug == "" {
				slug = "project"
			}
		}
		if !regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`).MatchString(slug) && err == nil {
			err = NewValueError("slug must be 1-64 lowercase letters, digits or hyphens.")
		}
		icon := line("icon", 64, false)
		ws, e := workspace()
		if e != nil {
			return nil, e
		}
		v, e := write("POST", "/api/project/", "create project", map[string]any{"name": pname, "slug": slug, "icon": icon, "workspaceId": ws})
		return finish(map[string]any{"created": true, "project": kaneoProject(v, ws)}, e)
	case "project_update":
		pid := line("project_id", 128, true)
		if !present("name") && !present("slug") && !present("icon") && !present("description") && !present("is_public") {
			return nil, NewValueError("Provide at least one field to update.")
		}
		v, e := read("/api/project/"+url.PathEscape(pid), nil)
		if e != nil {
			return nil, e
		}
		current := kaneoObject(v)
		if current == nil {
			return nil, NewValueError("Upstream project response was not an object.")
		}
		payload := map[string]any{}
		for _, f := range []string{"name", "icon", "slug", "description"} {
			value := PyString(FirstTruthy(current[f], ""))
			if present(f) {
				value = str(f)
			}
			if f == "description" {
				value, e = kaneoDescription(value, f, 20000)
			} else {
				lim := 64
				if f == "name" {
					lim = 200
				}
				value, e = kaneoLine(value, f, lim, f != "icon")
			}
			if e != nil {
				return nil, e
			}
			payload[f] = value
		}
		if !regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`).MatchString(payload["slug"].(string)) {
			return nil, NewValueError("slug must be 1-64 lowercase letters, digits or hyphens.")
		}
		public := Truthy(current["isPublic"])
		if present("is_public") {
			public, err = BoolArg(a, "is_public", false)
		}
		payload["isPublic"] = public
		v, e = write("PUT", "/api/project/"+url.PathEscape(pid), "update project", payload)
		if !Truthy(v) {
			v = payload
		}
		return finish(map[string]any{"updated": true, "project": kaneoProject(v, "")}, e)
	case "project_delete":
		pid := line("project_id", 128, true)
		v, e := write("DELETE", "/api/project/"+url.PathEscape(pid), "delete project", nil)
		return finish(map[string]any{"deleted": true, "project_id": pid, "project": kaneoProject(v, "")}, e)
	case "task_create":
		pid := line("project_id", 128, true)
		title := line("title", 512, true)
		status := line("status", 64, false)
		description := desc("description", 20000)
		priority := str("priority")
		if err == nil {
			priority, err = kaneoPriority(priority)
		}
		payload := map[string]any{"title": title, "description": description, "priority": priority}
		if err != nil {
			return nil, err
		}
		if status == "" {
			v, e := read("/api/task/tasks/"+url.PathEscape(pid), nil)
			if e != nil {
				return nil, e
			}
			for _, c := range kaneoRows(kaneoObject(kaneoBoard(v))["columns"]) {
				m := kaneoObject(c)
				status = strings.TrimSpace(PyString(FirstTruthy(m["slug"], m["name"], m["id"], "")))
				if status != "" {
					break
				}
			}
			if status == "" {
				status = "to-do"
			}
		}
		payload["status"] = status
		due := str("due_date")
		if strings.TrimSpace(due) != "" {
			value, e := kaneoDate(due)
			if e != nil {
				return nil, e
			}
			payload["dueDate"] = value
		}
		assignee := str("assignee_id")
		if strings.TrimSpace(assignee) != "" {
			payload["userId"], err = kaneoLine(assignee, "assignee_id", 128, true)
		}
		v, e := write("POST", "/api/task/"+url.PathEscape(pid), "create task", payload)
		return finish(map[string]any{"created": true, "project_id": pid, "task": kaneoTask(v)}, e)
	case "task_update":
		tid := line("task_id", 128, true)
		payload := map[string]any{}
		if present("title") {
			payload["title"] = line("title", 512, true)
		}
		if present("description") {
			payload["description"] = desc("description", 20000)
		}
		if present("priority") {
			v := str("priority")
			if err == nil {
				payload["priority"], err = kaneoPriority(v)
			}
		}
		if len(payload) == 0 && err == nil {
			err = NewValueError("Provide at least one field to update.")
		}
		v, e := write("PATCH", "/api/task/"+url.PathEscape(tid), "update task", payload)
		return finish(map[string]any{"updated": true, "task": kaneoTask(v)}, e)
	case "task_move":
		tid := line("task_id", 128, true)
		status := line("status", 64, false)
		pid := line("project_id", 128, false)
		if pid == "" && status == "" && err == nil {
			err = NewValueError("Provide status, project_id, or both.")
		}
		path := "/api/task/status/" + url.PathEscape(tid)
		payload := map[string]any{"status": status}
		if pid != "" {
			path = "/api/task/move/" + url.PathEscape(tid)
			payload = map[string]any{"destinationProjectId": pid}
			if status != "" {
				payload["destinationStatus"] = status
			}
		}
		v, e := write("PUT", path, "move task", payload)
		return finish(map[string]any{"moved": true, "requested_status": kaneoNullable(status), "requested_project_id": kaneoNullable(pid), "task": kaneoTask(v)}, e)
	case "task_assign":
		tid := line("task_id", 128, true)
		assignee := line("assignee_id", 128, false)
		v, e := write("PUT", "/api/task/assignee/"+url.PathEscape(tid), "assign task", map[string]any{"userId": kaneoNullable(assignee)})
		return finish(map[string]any{"updated": true, "task": kaneoTask(v)}, e)
	case "task_due_date_set":
		tid := line("task_id", 128, true)
		due := str("due_date")
		var val any
		if strings.TrimSpace(due) != "" && err == nil {
			val, err = kaneoDate(due)
		}
		v, e := write("PUT", "/api/task/due-date/"+url.PathEscape(tid), "change task due date", map[string]any{"dueDate": val})
		return finish(map[string]any{"updated": true, "task": kaneoTask(v)}, e)
	case "task_delete":
		tid := line("task_id", 128, true)
		v, e := write("DELETE", "/api/task/"+url.PathEscape(tid), "delete task", nil)
		return finish(map[string]any{"deleted": true, "task_id": tid, "task": kaneoTask(v)}, e)
	case "comment_create", "comment_update", "comment_delete":
		field, method, flag := "comment_id", "PUT", "updated"
		if suffix == "comment_create" {
			field = "task_id"
			method = "POST"
			flag = "created"
		}
		if suffix == "comment_delete" {
			method = "DELETE"
			flag = "deleted"
		}
		id := line(field, 128, true)
		var payload any
		if suffix != "comment_delete" {
			text := desc("content", 10000)
			if strings.TrimSpace(text) == "" && err == nil {
				err = NewValueError("content is required.")
			}
			payload = map[string]any{"content": text}
		}
		action := strings.TrimPrefix(suffix, "comment_") + " comment"
		v, e := write(method, "/api/comment/"+url.PathEscape(id), action, payload)
		result := map[string]any{flag: true, "comment": kaneoComment(v)}
		if suffix == "comment_create" {
			result["task_id"] = id
		}
		return finish(result, e)
	case "label_create":
		labelName := line("name", 200, true)
		color := line("color", 64, true)
		task := line("task_id", 128, false)
		ws, e := workspace()
		if e != nil {
			return nil, e
		}
		payload := map[string]any{"name": labelName, "color": color, "workspaceId": ws}
		if task != "" {
			payload["taskId"] = task
		}
		v, e := write("POST", "/api/label/", "create label", payload)
		return finish(map[string]any{"created": true, "label": kaneoLabel(v)}, e)
	case "label_update":
		lid := line("label_id", 128, true)
		if !present("name") && !present("color") {
			return nil, NewValueError("Provide at least one field to update.")
		}
		v, e := read("/api/label/"+url.PathEscape(lid), nil)
		if e != nil {
			return nil, e
		}
		if !Truthy(v) {
			v = map[string]any{}
		}
		current := kaneoObject(v)
		if current == nil {
			return nil, NewValueError("Upstream label response was not an object.")
		}
		payload := map[string]any{}
		for _, f := range []string{"name", "color"} {
			val := PyString(FirstTruthy(current[f], ""))
			if present(f) {
				val = str(f)
			}
			lim := 64
			if f == "name" {
				lim = 200
			}
			val, e = kaneoLine(val, f, lim, true)
			if e != nil {
				return nil, e
			}
			payload[f] = val
		}
		v, e = write("PUT", "/api/label/"+url.PathEscape(lid), "update label", payload)
		return finish(map[string]any{"updated": true, "label": kaneoLabel(v)}, e)
	case "label_delete":
		lid := line("label_id", 128, true)
		if err != nil {
			return nil, err
		}
		v, r, e := k.request(ctx, key, "DELETE", "/api/label/"+url.PathEscape(lid), nil, nil, true, "delete label", 200, 202, 204)
		if e != nil {
			return nil, e
		}
		if !Truthy(v) {
			v = map[string]any{}
		}
		summary := kaneoLabel(v)
		return finish(map[string]any{"deleted": r.StatusCode != 202, "pending_deletion": r.StatusCode == 202 || Truthy(summary["pendingDeletion"]), "label": summary}, nil)
	case "task_label_assign":
		lid := line("label_id", 128, true)
		tid := line("task_id", 128, true)
		v, e := write("PUT", "/api/label/"+url.PathEscape(lid)+"/task", "assign label to task", map[string]any{"taskId": tid})
		return finish(map[string]any{"assigned": true, "task_id": tid, "label": kaneoLabel(v)}, e)
	case "task_label_remove":
		lid := line("label_id", 128, true)
		v, e := write("DELETE", "/api/label/"+url.PathEscape(lid)+"/task", "remove task label", nil)
		return finish(map[string]any{"removed": true, "label": kaneoLabel(v)}, e)
	}
	return nil, NewValueError("unknown Kaneo tool")
}
