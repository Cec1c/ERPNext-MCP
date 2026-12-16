package frappe

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// ErrorKind classifies HTTP 403 errors so weaker models never falsely conclude "no permission".
const (
	ErrorKindFieldNotPermitted       = "field_not_permitted"
	ErrorKindChildTableRequiresParent = "child_table_requires_parent"
	ErrorKindDocTypeNotFound         = "doctype_not_found_or_misspelled"
	ErrorKindPermissionDenied        = "permission_denied"
)

// ERPNextError represents a decoded Frappe/ERPNext error with structured server messages and 403 triage.
type ERPNextError struct {
	Message              string
	StatusCode           int
	ExcType              string
	Exception            string
	ServerMessages       []map[string]any
	TransactionRolledBack *bool
	ErrorKind            string
	Hint                 string
	Candidates           []map[string]any
	EffectivePermissions map[string]any
}

func (e *ERPNextError) Error() string {
	return e.Message
}

// FatalMessages returns fatal _server_messages entries, falling back to the top-level message.
func (e *ERPNextError) FatalMessages() []map[string]any {
	var fatal []map[string]any
	for _, m := range e.ServerMessages {
		if b, ok := m["is_fatal"].(bool); ok && b {
			fatal = append(fatal, m)
		}
	}
	if len(fatal) > 0 {
		return fatal
	}
	return []map[string]any{{"message": e.Message, "is_fatal": true}}
}

// Warnings returns non-fatal _server_messages entries.
func (e *ERPNextError) Warnings() []map[string]any {
	warnings := make([]map[string]any, 0)
	for _, m := range e.ServerMessages {
		if b, ok := m["is_fatal"].(bool); !ok || !b {
			warnings = append(warnings, m)
		}
	}
	return warnings
}

// AsMap serializes the error into a consistent inline JSON map for tool responses.
func (e *ERPNextError) AsMap() map[string]any {
	var rolledBack any
	if e.TransactionRolledBack != nil {
		rolledBack = *e.TransactionRolledBack
	}
	m := map[string]any{
		"message":                 e.Message,
		"error_summary":           e.Message,
		"http_status":             e.StatusCode,
		"exception_type":          nilIfEmptyStr(e.ExcType),
		"exception":               nilIfEmptyStr(e.Exception),
		"warnings":                e.Warnings(),
		"errors":                  e.FatalMessages(),
		"server_messages":         nonNilSlice(e.ServerMessages),
		"transaction_rolled_back": rolledBack,
	}
	if e.ErrorKind != "" {
		m["error_kind"] = e.ErrorKind
	}
	if e.Hint != "" {
		m["hint"] = e.Hint
	}
	if len(e.Candidates) > 0 {
		m["candidates"] = e.Candidates
	}
	if len(e.EffectivePermissions) > 0 {
		m["effective_permissions"] = e.EffectivePermissions
	}
	return m
}

// DecodeServerMessages decodes Frappe's double-JSON nested _server_messages without losing metadata.
func DecodeServerMessages(raw any) []map[string]any {
	if raw == nil {
		return []map[string]any{}
	}
	decoded := raw
	if s, ok := decoded.(string); ok {
		if strings.TrimSpace(s) == "" {
			return []map[string]any{}
		}
		var parsed any
		if err := json.Unmarshal([]byte(s), &parsed); err != nil {
			return []map[string]any{{"message": s, "is_fatal": false}}
		}
		decoded = parsed
	}
	items, ok := decoded.([]any)
	if !ok {
		items = []any{decoded}
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		parsed := item
		if s, ok := parsed.(string); ok {
			var inner any
			if err := json.Unmarshal([]byte(s), &inner); err == nil {
				parsed = inner
			} else {
				parsed = map[string]any{"message": s}
			}
		}
		m, ok := parsed.(map[string]any)
		if !ok {
			m = map[string]any{"message": fmt.Sprintf("%v", parsed)}
		}
		normalized := make(map[string]any, len(m)+2)
		for k, v := range m {
			normalized[k] = v
		}
		if msg, ok := normalized["message"]; !ok || msg == nil || fmt.Sprintf("%v", msg) == "" {
			normalized["message"] = fmt.Sprintf("%v", parsed)
		} else {
			normalized["message"] = fmt.Sprintf("%v", msg)
		}
		normalized["is_fatal"] = isTruthy(normalized["raise_exception"])
		out = append(out, normalized)
	}
	return out
}

// BuildPayloadError creates a structured ERPNextError from a decoded Frappe JSON error payload.
func BuildPayloadError(payload map[string]any, statusCode int) *ERPNextError {
	msgs := DecodeServerMessages(payload["_server_messages"])
	var fatalTexts []string
	for _, m := range msgs {
		if b, ok := m["is_fatal"].(bool); ok && b {
			fatalTexts = append(fatalTexts, fmt.Sprintf("%v", m["message"]))
		}
	}
	excType := stringField(payload, "exc_type")
	exception := stringField(payload, "exception")
	summary := strings.Join(fatalTexts, "; ")
	if summary == "" {
		switch {
		case exception != "":
			summary = exception
		case excType != "":
			summary = excType
		case payload["message"] != nil && fmt.Sprintf("%v", payload["message"]) != "":
			summary = fmt.Sprintf("%v", payload["message"])
		default:
			if statusCode > 0 {
				summary = fmt.Sprintf("ERPNext HTTP %d error", statusCode)
			} else {
				summary = "Unknown ERPNext error"
			}
		}
	}
	return &ERPNextError{
		Message:        summary,
		StatusCode:     statusCode,
		ExcType:        excType,
		Exception:      exception,
		ServerMessages: msgs,
	}
}

// BuildRawError builds a structured ERPNextError from raw HTTP response bytes and status code.
func BuildRawError(raw []byte, statusCode int) *ERPNextError {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err == nil && payload != nil {
		return BuildPayloadError(payload, statusCode)
	}
	snippet := string(raw)
	if len(snippet) > 500 {
		snippet = snippet[:500]
	}
	return &ERPNextError{
		Message:    fmt.Sprintf("ERPNext HTTP %d: %s", statusCode, strings.TrimSpace(snippet)),
		StatusCode: statusCode,
	}
}

// TriageContext carries context for 403 semantic triage.
type TriageContext struct {
	Method    string
	Path      string
	DocType   string
	Name      string
	HasParent bool
}

// TriageEnrichment holds optional live metadata lookup results from internal/schema.
type TriageEnrichment struct {
	IsChildTable         bool
	ParentDocTypes       []string
	DocTypeExists        *bool
	Candidates           []map[string]any
	EffectivePermissions map[string]any
}

// TriageEnricher optionally enriches HTTP 403 errors using non-admin-safe metadata lookups.
type TriageEnricher func(ctx context.Context, client *Client, tctx TriageContext) TriageEnrichment

var (
	fieldNotPermittedRe = regexp.MustCompile(`(?i)field not permitted in query[:\s]*['"\x60]?([A-Za-z0-9_.\-]+)?['"\x60]?`)
	insufficientPermRe  = regexp.MustCompile(`(?i)insufficient permission for\s+([^\.\n<]+)`)
	noPermissionRe      = regexp.MustCompile(`(?i)(?:not permitted|no permission|does not have permission|permissionerror)`)
	childTableMsgRe     = regexp.MustCompile(`(?i)(?:child table|parent.*required|cannot.*child)`)
)

// Triage403 classifies a 403 ERPNextError into a concrete error_kind and actionable hint.
func Triage403(ctx context.Context, client *Client, errObj *ERPNextError, tctx TriageContext, enrich TriageEnricher) {
	if errObj == nil || errObj.StatusCode != 403 {
		return
	}
	combined := strings.Join([]string{errObj.Message, errObj.Exception, errObj.ExcType}, " | ")
	dt := tctx.DocType
	if dt == "" {
		if m := insufficientPermRe.FindStringSubmatch(combined); len(m) > 1 {
			dt = strings.TrimSpace(m[1])
		}
	}

	// 1. Field not permitted in query (most common false-positive 403).
	if m := fieldNotPermittedRe.FindStringSubmatch(combined); len(m) > 0 {
		errObj.ErrorKind = ErrorKindFieldNotPermitted
		badField := ""
		if len(m) > 1 {
			badField = strings.TrimSpace(m[1])
		}
		if badField != "" && dt != "" {
			errObj.Hint = fmt.Sprintf(
				"Field %q is misspelled, restricted by permlevel, or not allowed in list queries on %q. Call erpnext_doctype_schema(doctype=%q) to check readable fields and retry without %q.",
				badField, dt, dt, badField,
			)
		} else if dt != "" {
			errObj.Hint = fmt.Sprintf(
				"One or more requested fields are not permitted in list queries on %q. Call erpnext_doctype_schema(doctype=%q) to inspect readable fields.",
				dt, dt,
			)
		} else {
			errObj.Hint = "One or more requested fields are not permitted in this query. Inspect the DocType schema with erpnext_doctype_schema and retry with permitted fields."
		}
		return
	}

	// 2. Explicit child table hint in message.
	if childTableMsgRe.MatchString(combined) && !tctx.HasParent {
		errObj.ErrorKind = ErrorKindChildTableRequiresParent
		if dt != "" {
			errObj.Hint = fmt.Sprintf(
				"%q is a child table and cannot be queried directly without its parent DocType. Call erpnext_doc_list(doctype=%q, parent='<ParentDocType>') instead.",
				dt, dt,
			)
		} else {
			errObj.Hint = "Child tables cannot be queried directly without a parent DocType. Pass parent='<ParentDocType>' to erpnext_doc_list."
		}
		return
	}

	// Run optional non-admin enricher if available to disambiguate child table vs nonexistent DocType vs real permission denial.
	var info TriageEnrichment
	if enrich != nil && dt != "" {
		info = enrich(ctx, client, TriageContext{
			Method:    tctx.Method,
			Path:      tctx.Path,
			DocType:   dt,
			Name:      tctx.Name,
			HasParent: tctx.HasParent,
		})
	}

	// 3. Child table queried directly without parent=.
	if info.IsChildTable && !tctx.HasParent {
		errObj.ErrorKind = ErrorKindChildTableRequiresParent
		if len(info.ParentDocTypes) > 0 {
			errObj.Hint = fmt.Sprintf(
				"%q is a child table and cannot be queried directly via /api/resource. Retry with erpnext_doc_list(doctype=%q, parent=%q).",
				dt, dt, info.ParentDocTypes[0],
			)
		} else {
			errObj.Hint = fmt.Sprintf(
				"%q is a child table and cannot be queried directly via /api/resource. Retry with erpnext_doc_list(doctype=%q, parent='<ParentDocType>').",
				dt, dt,
			)
		}
		return
	}

	// 4. DocType misspelled or does not exist (Frappe returns 403 to non-admins to hide existence).
	if info.DocTypeExists != nil && !*info.DocTypeExists {
		errObj.ErrorKind = ErrorKindDocTypeNotFound
		errObj.Candidates = info.Candidates
		if len(info.Candidates) > 0 {
			var names []string
			for _, c := range info.Candidates {
				if n, ok := c["doctype"].(string); ok && n != "" {
					if zh, ok := c["label_zh"].(string); ok && zh != "" {
						names = append(names, fmt.Sprintf("%s (%s)", n, zh))
					} else {
						names = append(names, n)
					}
				}
			}
			errObj.Hint = fmt.Sprintf(
				"DocType %q was not found or is misspelled (Frappe returns 403 for unknown DocTypes to non-admin users). Did you mean: %s? Or call erpnext_resolve_doctype(query=%q).",
				dt, strings.Join(names, ", "), dt,
			)
		} else {
			errObj.Hint = fmt.Sprintf(
				"DocType %q was not found or is not accessible to this user (Frappe returns 403 for misspelled DocTypes to non-admins). Call erpnext_resolve_doctype(query=%q) to look up the exact DocType name.",
				dt, dt,
			)
		}
		return
	}

	// 5. Genuine permission denied on an existing DocType (or generic 403).
	errObj.ErrorKind = ErrorKindPermissionDenied
	if len(info.EffectivePermissions) > 0 {
		errObj.EffectivePermissions = info.EffectivePermissions
		errObj.Hint = fmt.Sprintf(
			"This user lacks permission for %s on %q. Effective permissions on %q are attached in effective_permissions.",
			fallbackStr(tctx.Method, "this operation"), dt, dt,
		)
	} else if dt != "" {
		if dt == "DocType" || dt == "Custom Field" || dt == "Property Setter" {
			errObj.Hint = fmt.Sprintf(
				"Non-System-Manager accounts cannot read system DocType %q directly. Use erpnext_doctype_schema or erpnext_resolve_doctype instead of querying %q.",
				dt, dt,
			)
		} else {
			errObj.Hint = fmt.Sprintf(
				"Permission denied on %q. If unsure of the exact DocType name or whether it is a child table, call erpnext_resolve_doctype(query=%q) or erpnext_doctype_schema(doctype=%q).",
				dt, dt, dt,
			)
		}
	} else if noPermissionRe.MatchString(combined) {
		errObj.Hint = "Permission denied by ERPNext. Check user roles, permissions, or whether the target DocType/method name is spelled correctly."
	} else {
		errObj.Hint = "HTTP 403 returned by ERPNext. Verify DocType/field names with erpnext_resolve_doctype or erpnext_doctype_schema."
	}
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	return fmt.Sprintf("%v", v)
}

func isTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case int:
		return x != 0
	case string:
		return x != "" && x != "0" && strings.ToLower(x) != "false"
	default:
		return true
	}
}

func nilIfEmptyStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nonNilSlice(s []map[string]any) []map[string]any {
	if s == nil {
		return []map[string]any{}
	}
	return s
}

func fallbackStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
