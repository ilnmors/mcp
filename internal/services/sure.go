package services

import (
	"context"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/limits"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
	"github.com/ilnmors/ilnmors-mcp/internal/transfers"
)

const sureImportMaxBytes int64 = 10 * 1024 * 1024

var sureImportContentTypes = []string{"text/csv", "text/plain", "application/vnd.ms-excel", "application/csv", "application/x-ndjson", "application/ndjson", "application/json", "application/octet-stream"}
var sureImportConfigFields = []string{"date_col_label", "amount_col_label", "name_col_label", "category_col_label", "tags_col_label", "notes_col_label", "account_col_label", "qty_col_label", "ticker_col_label", "price_col_label", "entity_type_col_label", "currency_col_label", "exchange_operating_mic_col_label", "date_format", "number_format", "signage_convention", "col_sep", "amount_type_strategy", "amount_type_inflow_value", "rows_to_skip"}
var sureReadOnlyMCPTools = map[string]bool{"get_accounts": true, "get_transactions": true, "get_categories": true, "get_budgets": true}

// RuntimeError preserves the exception name in Python write-error messages.
type RuntimeError struct{ Message string }

func (e *RuntimeError) Error() string { return e.Message }

type sureAdapter struct {
	cfg        *config.AppConfig
	creds      store.CredentialStore
	client     *http.Client
	base, mode string
}

func sureTrimLimit(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
func sureText(s, field string, n int, required bool) (string, error) {
	s = strings.TrimSpace(s)
	if required && s == "" {
		return "", NewValueError("%s is required", field)
	}
	if RuneLen(s) > n {
		return "", NewValueError("%s must be at most %d characters", field, n)
	}
	return s, nil
}
func sureID(s, field string) (string, error) { return sureText(s, field, 128, true) }
func surePagination(payload any, page, limit int) map[string]any {
	meta := map[string]any{"page": page, "per_page": limit, "total_count": nil, "total_pages": nil, "next_page": nil}
	p, _ := ObjectValue(payload)
	b, ok := ObjectValue(p["pagination"])
	if !ok {
		return meta
	}
	current, ok := IntValue(FirstTruthy(b["page"], page))
	if !ok {
		current = page
	}
	total, _ := IntValue(FirstTruthy(b["total_pages"], 0))
	count, _ := IntValue(FirstTruthy(b["total_count"], 0))
	meta["page"] = current
	meta["total_pages"] = total
	meta["total_count"] = count
	if total != 0 && current < total {
		meta["next_page"] = current + 1
	}
	return meta
}
func sureNextPage(payload any) any {
	p, ok := ObjectValue(payload)
	if !ok {
		return payload
	}
	if _, ok = ObjectValue(p["pagination"]); ok {
		p["next_page"] = surePagination(p, 1, 25)["next_page"]
	}
	return p
}
func sureEnvelope(payload any, key string, page, limit int) any {
	p, _ := ObjectValue(payload)
	rows, ok := ArrayValue(p[key])
	if !ok {
		rows = []any{}
	}
	m := surePagination(payload, page, limit)
	m["count"] = len(rows)
	m[key] = rows
	return m
}
func sureWriteError(r *HTTPResponse) error {
	if r.StatusCode < 300 {
		return nil
	}
	if r.StatusCode < 400 {
		return &RuntimeError{fmt.Sprintf("HTTP %d redirect refused", r.StatusCode)}
	}
	detail := ""
	p, e := r.JSON()
	if e == nil {
		if m, ok := ObjectValue(p); ok {
			v := FirstTruthy(m["message"], m["error"], m["errors"])
			if Truthy(v) {
				detail = sureTrimLimit(PyString(v), 300)
			}
		}
	} else {
		detail = sureTrimLimit(strings.TrimSpace(string(r.Body)), 300)
	}
	if r.StatusCode == 409 || r.StatusCode == 412 {
		if detail == "" {
			detail = "conflict"
		}
		return &RuntimeError{fmt.Sprintf("HTTP %d conflict: %s", r.StatusCode, detail)}
	}
	if detail != "" {
		return &RuntimeError{fmt.Sprintf("HTTP %d: %s", r.StatusCode, detail)}
	}
	return &RuntimeError{fmt.Sprintf("HTTP %d", r.StatusCode)}
}
func (s *sureAdapter) request(ctx context.Context, key, method, path string, q url.Values, body any, write bool) (any, error) {
	r, e := DoRequest(ctx, s.cfg, s.client, RequestOptions{Method: method, BaseURL: s.base, Path: path, Query: q, Headers: http.Header{"X-Api-Key": {key}, "Accept": {"application/json"}}, JSONBody: body, NoRedirect: write && method != http.MethodGet})
	if e != nil {
		return nil, e
	}
	if write {
		e = sureWriteError(r)
	} else {
		e = r.EnsureSuccess()
	}
	if e != nil {
		return nil, e
	}
	if len(r.Body) == 0 || r.StatusCode == 204 {
		return map[string]any{}, nil
	}
	return r.JSON()
}
func (s *sureAdapter) callMCP(ctx context.Context, key, name string, args map[string]any) (any, error) {
	if !sureReadOnlyMCPTools[name] {
		return nil, fmt.Errorf("Sure tool %s is not in read-only allowlist", PyRepr(name))
	}
	r, e := DoRequest(ctx, s.cfg, s.client, RequestOptions{Method: "POST", BaseURL: s.base, Path: "/mcp", Headers: http.Header{"Authorization": {"Bearer " + key}, "Accept": {"application/json, text/event-stream"}}, JSONBody: map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}})
	if e != nil {
		return nil, e
	}
	if e = r.EnsureSuccess(); e != nil {
		return nil, e
	}
	p, e := r.JSON()
	if e != nil {
		return nil, e
	}
	m, ok := ObjectValue(p)
	if !ok || m["error"] != nil {
		return nil, NewValueError("Sure MCP returned a JSON-RPC error or invalid response")
	}
	res, ok := ObjectValue(m["result"])
	if !ok || Truthy(res["isError"]) {
		return nil, NewValueError("Sure MCP returned a tool error or invalid result")
	}
	return res, nil
}

// RegisterSure registers the per-user Sure tools for the home catalog.
func RegisterSure(cat *catalog.Catalog, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) *catalog.Catalog {
	RegisterCredentialSpec("sure", "Sure", "token")
	if ServiceBaseURL(cfg, "sure") == "" || !HasAnyUserFor(cfg, credStore, "sure", "token") {
		return cat
	}
	mode, _ := ValueString(ServiceSetting(cfg, "sure", "mode"))
	s := &sureAdapter{cfg, credStore, httpClient, ServiceBaseURL(cfg, "sure"), strings.ToLower(strings.TrimSpace(mode))}
	tools := []catalog.ToolDef{}
	for _, d := range sureToolSpecs {
		d := d
		tools = append(tools, Tool(d.name, d.description, d.readOnly, d.destructive, d.idempotent, true, SchemaObject(d.required, d.properties), func(ctx context.Context, args map[string]any) (any, error) {
			if d.name == "sure_import_transfer_info_get" {
				return BuildTransferInfoJSON(TransferInfo{Service: "sure", Kind: "import", Domain: "home", Upload: true, MaxUploadSize: sureImportMaxBytes, ContentTypes: sureImportContentTypes, Params: map[string]string{"type": "Import type: TransactionImport (CSV, default) or SureImport (Sure NDJSON)", "account_id": "optional target account UUID for a CSV transaction import", "publish": "true to queue the import for processing immediately once configured", "columns": "optional column mapping fields (date_col_label, amount_col_label, name_col_label, category_col_label, tags_col_label, notes_col_label, account_col_label, currency_col_label, date_format, number_format, signage_convention, col_sep, rows_to_skip, ...)"}}), nil
			}
			creds, e := ResolveUserCreds(ctx, cfg, credStore, "sure")
			if e != nil {
				return nil, e
			}
			result, e := s.run(ctx, CredValue(creds, "token"), d.name, args)
			if e != nil {
				if _, ok := e.(*ValueError); ok && d.name != "sure_accounts_summary_get" && !strings.HasPrefix(e.Error(), "Sure MCP returned") {
					return d.prefix + ": " + e.Error(), nil
				}
				return d.prefix + ": " + limits.SanitizeError(e, CredValue(creds, "token")), nil
			}
			return FormatJSON(result, MaxChars(cfg)), nil
		}))
	}
	return AppendTools(cat, tools...)
}

type sureToolSpec struct {
	name, description, prefix         string
	readOnly, destructive, idempotent bool
	required                          []string
	properties                        map[string]any
}

var sureToolSpecs = []sureToolSpec{
	{name: "sure_accounts_summary_get", description: "Return financial accounts and balances visible to the logged-in user from Sure (strictly read-only).", prefix: "Error querying Sure accounts", readOnly: true, destructive: false, idempotent: true, required: []string{}, properties: sureProperties(`{"page": {"type": "integer", "default": 1}, "limit": {"type": "integer", "default": 25}}`)},
	{name: "sure_account_balances_list", description: "List Sure account balance snapshots (balance history) for the logged-in user (read-only).", prefix: "Error listing Sure account balances", readOnly: true, destructive: false, idempotent: true, required: []string{}, properties: sureProperties(`{"account_id": {"type": "string", "default": ""}, "start_date": {"type": "string", "default": ""}, "end_date": {"type": "string", "default": ""}, "currency": {"type": "string", "default": ""}, "page": {"type": "integer", "default": 1}, "limit": {"type": "integer", "default": 25}}`)},
	{name: "sure_balance_get", description: "Get one Sure balance snapshot by UUID for the logged-in user (read-only).", prefix: "Error reading Sure balance", readOnly: true, destructive: false, idempotent: true, required: []string{"balance_id"}, properties: sureProperties(`{"balance_id": {"type": "string"}}`)},
	{name: "sure_budgets_list", description: "List Sure budgets visible to the logged-in user (read-only).", prefix: "Error listing Sure budgets", readOnly: true, destructive: false, idempotent: true, required: []string{}, properties: sureProperties(`{"start_date": {"type": "string", "default": ""}, "end_date": {"type": "string", "default": ""}, "page": {"type": "integer", "default": 1}, "limit": {"type": "integer", "default": 25}}`)},
	{name: "sure_budget_get", description: "Get one Sure budget by UUID for the logged-in user (read-only).", prefix: "Error reading Sure budget", readOnly: true, destructive: false, idempotent: true, required: []string{"budget_id"}, properties: sureProperties(`{"budget_id": {"type": "string"}}`)},
	{name: "sure_transactions_query", description: "Query Sure transactions visible to the logged-in user by date range, category, or merchant (read-only).", prefix: "Error querying Sure transactions", readOnly: true, destructive: false, idempotent: true, required: []string{}, properties: sureProperties(`{"start_date": {"type": "string", "default": ""}, "end_date": {"type": "string", "default": ""}, "category": {"type": "string", "default": ""}, "search": {"type": "string", "default": ""}, "limit": {"type": "integer", "default": 30}, "page": {"type": "integer", "default": 1}, "account_id": {"type": "string", "default": ""}, "nature": {"type": "string", "default": ""}}`)},
	{name: "sure_account_get", description: "Get one Sure account visible to the logged-in user by UUID.", prefix: "Error reading Sure account", readOnly: true, destructive: false, idempotent: true, required: []string{"account_id"}, properties: sureProperties(`{"account_id": {"type": "string"}}`)},
	{name: "sure_categories_list", description: "List Sure transaction categories visible to the logged-in user (paginated, read-only).", prefix: "Error listing Sure categories", readOnly: true, destructive: false, idempotent: true, required: []string{}, properties: sureProperties(`{"limit": {"type": "integer", "default": 50}, "page": {"type": "integer", "default": 1}}`)},
	{name: "sure_category_get", description: "Get one Sure category visible to the logged-in user by UUID.", prefix: "Error reading Sure category", readOnly: true, destructive: false, idempotent: true, required: []string{"category_id"}, properties: sureProperties(`{"category_id": {"type": "string"}}`)},
	{name: "sure_category_create", description: "Create a Sure category for the logged-in user (REST write).", prefix: "Error creating Sure category", readOnly: false, destructive: false, idempotent: false, required: []string{"name"}, properties: sureProperties(`{"name": {"type": "string"}, "color": {"type": "string", "default": ""}, "icon": {"type": "string", "default": ""}, "parent_id": {"type": "string", "default": ""}}`)},
	{name: "sure_transaction_get", description: "Get one Sure transaction visible to the logged-in user by UUID.", prefix: "Error reading Sure transaction", readOnly: true, destructive: false, idempotent: true, required: []string{"transaction_id"}, properties: sureProperties(`{"transaction_id": {"type": "string"}}`)},
	{name: "sure_transaction_create", description: "Create a Sure transaction for the logged-in user (REST write).", prefix: "Error creating Sure transaction", readOnly: false, destructive: false, idempotent: false, required: []string{"account_id", "date", "amount", "name"}, properties: sureProperties(`{"account_id": {"type": "string"}, "date": {"type": "string"}, "amount": {"type": "number"}, "name": {"type": "string"}, "nature": {"type": "string", "default": "expense"}, "category_id": {"type": "string", "default": ""}, "merchant_id": {"type": "string", "default": ""}, "notes": {"type": "string", "default": ""}, "currency": {"type": "string", "default": ""}}`)},
	{name: "sure_transaction_update", description: "Update fields of a Sure transaction for the logged-in user (REST write).", prefix: "Error updating Sure transaction", readOnly: false, destructive: true, idempotent: true, required: []string{"transaction_id"}, properties: sureProperties(`{"transaction_id": {"type": "string"}, "name": {"type": ["string", "null"], "default": null}, "date": {"type": ["string", "null"], "default": null}, "amount": {"type": ["number", "null"], "default": null}, "nature": {"type": "string", "default": ""}, "category_id": {"type": ["string", "null"], "default": null}, "merchant_id": {"type": ["string", "null"], "default": null}, "notes": {"type": ["string", "null"], "default": null}}`)},
	{name: "sure_transaction_delete", description: "Delete a Sure transaction for the logged-in user (REST write).", prefix: "Error deleting Sure transaction", readOnly: false, destructive: true, idempotent: true, required: []string{"transaction_id"}, properties: sureProperties(`{"transaction_id": {"type": "string"}}`)},
	{name: "sure_transfers_list", description: "List Sure transfers (linked outflow/inflow transaction pairs) for the logged-in user (read-only).", prefix: "Error listing Sure transfers", readOnly: true, destructive: false, idempotent: true, required: []string{}, properties: sureProperties(`{"status": {"type": "string", "default": ""}, "account_id": {"type": "string", "default": ""}, "start_date": {"type": "string", "default": ""}, "end_date": {"type": "string", "default": ""}, "page": {"type": "integer", "default": 1}, "limit": {"type": "integer", "default": 25}}`)},
	{name: "sure_imports_list", description: "List Sure imports (CSV/NDJSON imports and their statuses) for the logged-in user (read-only).", prefix: "Error listing Sure imports", readOnly: true, destructive: false, idempotent: true, required: []string{}, properties: sureProperties(`{"status": {"type": "string", "default": ""}, "type": {"type": "string", "default": ""}, "page": {"type": "integer", "default": 1}, "limit": {"type": "integer", "default": 25}}`)},
	{name: "sure_import_transfer_info_get", description: "Return the raw-byte upload endpoint, parameters and limits for sure/import uploads (read-only).", prefix: "", readOnly: true, destructive: false, idempotent: true, required: []string{}, properties: sureProperties(`{}`)},
}

func sureProperties(raw string) map[string]any {
	v, _ := DecodeJSON([]byte(raw))
	m, _ := ObjectValue(v)
	return m
}

func (s *sureAdapter) run(ctx context.Context, key, name string, args map[string]any) (any, error) {
	// Validate argument types before applying Python defaults.
	a := map[string]any{}
	for _, spec := range sureToolSpecs {
		if spec.name != name {
			continue
		}
		for field, raw := range spec.properties {
			p, _ := ObjectValue(raw)
			if v, ok := ArgPresent(args, field); ok {
				typ := p["type"]
				if arr, ok := ArrayValue(typ); ok {
					typ = arr[0]
				}
				switch typ {
				case "string":
					if _, ok := ValueString(v); !ok {
						return nil, NewValueError("%s must be a string.", field)
					}
				case "integer":
					if _, e := IntArg(args, field, 0); e != nil {
						return nil, e
					}
				case "number":
					if _, e := FloatArg(args, field, 0); e != nil {
						return nil, e
					}
				}
				a[field] = v
			} else if def, ok := p["default"]; ok {
				a[field] = def
			}
		}
	}
	str := func(k string) string { v, _ := ValueString(a[k]); return v }
	trim := func(k string) string { return strings.TrimSpace(str(k)) }
	list := name == "sure_accounts_summary_get" || name == "sure_transactions_query" || strings.HasSuffix(name, "_list")
	page, limit := 1, 25
	if list {
		var ok bool
		page, ok = IntValue(a["page"])
		if !ok || page < 1 {
			return nil, NewValueError("page must be a positive integer")
		}
		limit, ok = IntValue(a["limit"])
		if !ok {
			return nil, NewValueError("limit must be an integer between 1 and 100")
		}
		if limit < 1 || limit > 100 {
			return nil, NewValueError("limit must be between 1 and 100")
		}
	}
	q := url.Values{}
	if list {
		q.Set("page", strconv.Itoa(page))
		q.Set("per_page", strconv.Itoa(limit))
	}
	switch name {
	case "sure_accounts_summary_get":
		if s.mode != "rest" {
			return s.callMCP(ctx, key, "get_accounts", map[string]any{"page": page, "page_size": limit})
		}
		v, e := s.request(ctx, key, "GET", "/api/v1/accounts", q, nil, false)
		return sureNextPage(v), e
	case "sure_transactions_query":
		nature := strings.ToLower(trim("nature"))
		if nature != "" && nature != "income" && nature != "expense" {
			return nil, NewValueError("nature must be 'income' or 'expense'")
		}
		m := map[string]any{"page": page}
		for _, k := range []string{"start_date", "end_date", "category", "search"} {
			if trim(k) != "" {
				m[k] = trim(k)
			}
		}
		if s.mode != "rest" {
			m["page_size"] = limit
			return s.callMCP(ctx, key, "get_transactions", m)
		}
		if v, ok := m["category"]; ok {
			m["category_id"] = v
			delete(m, "category")
		}
		if trim("account_id") != "" {
			v, e := sureID(str("account_id"), "account_id")
			if e != nil {
				return nil, e
			}
			m["account_id"] = v
		}
		if nature != "" {
			m["type"] = nature
		}
		for k, v := range m {
			q.Set(k, PyString(v))
		}
		v, e := s.request(ctx, key, "GET", "/api/v1/transactions", q, nil, false)
		return sureNextPage(v), e
	case "sure_categories_list":
		v, e := s.request(ctx, key, "GET", "/api/v1/categories", q, nil, false)
		return sureNextPage(v), e
	case "sure_account_balances_list", "sure_budgets_list", "sure_transfers_list", "sure_imports_list":
		resource := map[string]string{"sure_account_balances_list": "balances", "sure_budgets_list": "budgets", "sure_transfers_list": "transfers", "sure_imports_list": "imports"}[name]
		for _, field := range []string{"account_id", "start_date", "end_date", "currency", "status", "type"} {
			if trim(field) == "" {
				continue
			}
			v := trim(field)
			var e error
			switch field {
			case "account_id":
				v, e = sureID(v, field)
			case "start_date", "end_date":
				v, e = sureText(v, field, 32, true)
			case "status", "type":
				v, e = sureText(v, field, 64, true)
			case "currency":
				v = sureTrimLimit(strings.ToUpper(v), 8)
			}
			if e != nil {
				return nil, e
			}
			q.Set(field, v)
		}
		v, e := s.request(ctx, key, "GET", "/api/v1/"+resource, q, nil, resource == "transfers")
		if e != nil {
			return nil, e
		}
		if resource != "imports" {
			return sureEnvelope(v, resource, page, limit), nil
		}
		p, _ := ObjectValue(v)
		rows, ok := ArrayValue(p["data"])
		if !ok {
			rows = []any{}
		}
		meta, _ := ObjectValue(p["meta"])
		pages, _ := IntValue(meta["total_pages"])
		count, _ := IntValue(meta["total_count"])
		var next any
		if n, ok := IntValue(meta["next_page"]); ok && n > page && n != 0 {
			next = n
		}
		return map[string]any{"count": len(rows), "imports": rows, "page": page, "per_page": limit, "total_count": count, "total_pages": pages, "next_page": next}, nil
	case "sure_account_get", "sure_balance_get", "sure_budget_get", "sure_category_get", "sure_transaction_get", "sure_transaction_delete":
		singular := strings.TrimSuffix(strings.TrimPrefix(name, "sure_"), "_get")
		if name == "sure_transaction_delete" {
			singular = "transaction"
		}
		field := singular + "_id"
		id, e := sureID(str(field), field)
		if e != nil {
			return nil, e
		}
		method := "GET"
		write := false
		if name == "sure_transaction_delete" {
			method = "DELETE"
			write = true
		}
		resource := singular + "s"
		if singular == "category" {
			resource = "categories"
		}
		v, e := s.request(ctx, key, method, "/api/v1/"+resource+"/"+url.PathEscape(id), nil, nil, write)
		if e != nil {
			return nil, e
		}
		if write {
			return map[string]any{"id": id, "deleted": true, "result": v}, nil
		}
		return v, nil
	case "sure_category_create":
		n, e := sureText(str("name"), "name", 500, true)
		if e != nil {
			return nil, e
		}
		p := map[string]any{"name": n}
		for _, f := range []string{"color", "icon", "parent_id"} {
			if trim(f) == "" {
				continue
			}
			v := trim(f)
			switch f {
			case "color":
				v = sureTrimLimit(v, 32)
			case "icon":
				v = sureTrimLimit(v, 64)
			case "parent_id":
				v, e = sureID(v, f)
			}
			if e != nil {
				return nil, e
			}
			p[f] = v
		}
		v, e := s.request(ctx, key, "POST", "/api/v1/categories", nil, map[string]any{"category": p}, true)
		if e != nil {
			return nil, e
		}
		m, _ := ObjectValue(v)
		return map[string]any{"id": m["id"], "category": v}, nil
	case "sure_transaction_create", "sure_transaction_update":
		create := name == "sure_transaction_create"
		p := map[string]any{}
		path := "/api/v1/transactions"
		method := "POST"
		var e error
		if create {
			p["account_id"], e = sureID(str("account_id"), "account_id")
		} else {
			var id string
			id, e = sureID(str("transaction_id"), "transaction_id")
			path += "/" + url.PathEscape(id)
			method = "PATCH"
		}
		if e != nil {
			return nil, e
		}
		for _, field := range []string{"date", "name"} {
			if create || a[field] != nil {
				n := 500
				if field == "date" {
					n = 32
				}
				p[field], e = sureText(str(field), field, n, true)
				if e != nil {
					return nil, e
				}
			}
		}
		if create || a["amount"] != nil {
			amount, ok := FloatValue(a["amount"])
			if !ok || math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 {
				return nil, NewValueError("amount must be a positive number")
			}
			p["amount"] = amount
		}
		if create || trim("nature") != "" {
			n := strings.ToLower(trim("nature"))
			if n != "expense" && n != "income" && n != "inflow" && n != "outflow" {
				return nil, NewValueError("nature must be one of: expense, income, outflow, inflow")
			}
			p["nature"] = n
		}
		for _, field := range []string{"category_id", "merchant_id"} {
			if create && trim(field) == "" {
				continue
			}
			if a[field] != nil {
				if trim(field) == "" {
					p[field] = nil
				} else {
					p[field], e = sureID(str(field), field)
					if e != nil {
						return nil, e
					}
				}
			}
		}
		if create && trim("notes") != "" || !create && a["notes"] != nil {
			p["notes"], e = sureText(str("notes"), "notes", 5000, create)
			if e != nil {
				return nil, e
			}
		}
		if create && trim("currency") != "" {
			p["currency"] = sureTrimLimit(strings.ToUpper(trim("currency")), 8)
		}
		if len(p) == 0 {
			return nil, NewValueError("at least one field to update is required")
		}
		v, e := s.request(ctx, key, method, path, nil, map[string]any{"transaction": p}, true)
		if e != nil {
			return nil, e
		}
		m, _ := ObjectValue(v)
		id := m["id"]
		if !create {
			if _, ok := m["id"]; !ok {
				id = str("transaction_id")
			}
		}
		return map[string]any{"id": id, "transaction": v}, nil
	}
	return nil, NewValueError("unknown Sure tool")
}

// RegisterSureTransfers registers the CSV/NDJSON import upload outside MCP messages.
func RegisterSureTransfers(registry *transfers.TransferRegistry, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) error {
	RegisterCredentialSpec("sure", "Sure", "token")
	if ServiceBaseURL(cfg, "sure") == "" || !HasAnyUserFor(cfg, credStore, "sure", "token") {
		return nil
	}
	return registry.Register(transfers.TransferKind{Service: "sure", Kind: "import", Domain: "home", MaxBytes: sureImportMaxBytes, ContentTypes: sureImportContentTypes, Upload: func(ctx context.Context, in transfers.UploadRequest) (map[string]any, error) {
		requestCfg := in.Config
		if requestCfg == nil {
			requestCfg = cfg
		}
		ctx = reqctx.WithUser(ctx, reqctx.RequestUser{Email: in.User.Email, Name: in.User.Name, UserID: in.User.UserID, Role: in.User.Role})
		creds, e := ResolveUserCreds(ctx, requestCfg, credStore, "sure")
		if e != nil {
			return nil, e
		}
		kind := strings.TrimSpace(in.Params["type"])
		if kind == "" {
			kind = "TransactionImport"
		}
		if RuneLen(kind) > 64 {
			return nil, NewValueError("type must be at most 64 characters")
		}
		fields := map[string]string{"type": kind}
		if v := strings.TrimSpace(in.Params["account_id"]); v != "" {
			fields["account_id"], e = sureID(v, "account_id")
			if e != nil {
				return nil, e
			}
		}
		if strings.ToLower(strings.TrimSpace(in.Params["publish"])) == "true" {
			fields["publish"] = "true"
		}
		for _, field := range sureImportConfigFields {
			if v := strings.TrimSpace(in.Params[field]); v != "" {
				fields[field] = sureTrimLimit(v, 128)
			}
		}
		filename := strings.TrimSpace(in.Filename)
		filename = strings.ReplaceAll(filename, "\\", "/")
		if i := strings.LastIndex(filename, "/"); i >= 0 {
			filename = filename[i+1:]
		}
		if filename == "" {
			filename = "import.csv"
			if kind == "SureImport" {
				filename = "sure-import.ndjson"
			}
		}
		filename = sureTrimLimit(strings.ReplaceAll(filename, "\"", "'"), 255)
		reader, writer := io.Pipe()
		mp := multipart.NewWriter(writer)
		defer reader.Close()
		go func() {
			var err error
			defer func() {
				if err != nil {
					writer.CloseWithError(err)
				} else {
					writer.Close()
				}
			}()
			for k, v := range fields {
				if err = mp.WriteField(k, v); err != nil {
					return
				}
			}
			h := textproto.MIMEHeader{}
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
			h.Set("Content-Type", in.ContentType)
			var part io.Writer
			part, err = mp.CreatePart(h)
			if err != nil {
				return
			}
			if _, err = io.Copy(part, in.Body); err != nil {
				return
			}
			err = mp.Close()
		}()
		req, e := http.NewRequestWithContext(ctx, "POST", ServiceBaseURL(requestCfg, "sure")+"/api/v1/imports", reader)
		if e != nil {
			return nil, e
		}
		req.Header.Set("X-Api-Key", CredValue(creds, "token"))
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", mp.FormDataContentType())
		client, e := clientFor(requestCfg, httpClient, ClientOptions{NoRedirect: true})
		if e != nil {
			return nil, e
		}
		resp, e := client.Do(req)
		if e != nil {
			return nil, e
		}
		defer resp.Body.Close()
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			return nil, &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Sure denied the import upload (HTTP %d).", resp.StatusCode)}
		}
		if resp.StatusCode >= 400 {
			return nil, NewValueError("Sure rejected the import upload (HTTP %d).", resp.StatusCode)
		}
		raw, e := io.ReadAll(resp.Body)
		if e != nil {
			return nil, e
		}
		payload, e := DecodeJSON(raw)
		if e != nil {
			return nil, e
		}
		m, _ := ObjectValue(payload)
		data, ok := ObjectValue(m["data"])
		if !ok {
			return nil, NewValueError("unexpected Sure import response shape")
		}
		stats, _ := ObjectValue(data["stats"])
		return map[string]any{"id": data["id"], "type": FirstTruthy(data["type"], kind), "status": data["status"], "rows_count": stats["rows_count"], "import": data}, nil
	}})
}
