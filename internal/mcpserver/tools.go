package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/engine"
	"github.com/Cec1c/ERPNext-MCP/internal/frappe"
	"github.com/Cec1c/ERPNext-MCP/internal/requests"
	"github.com/Cec1c/ERPNext-MCP/internal/schema"
	"github.com/Cec1c/ERPNext-MCP/internal/state"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func boolPtr(b bool) *bool { return &b }

func readOnlyAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: boolPtr(false),
		IdempotentHint:  true,
		OpenWorldHint:   boolPtr(true),
	}
}

func writeAnnotations(title string, destructive bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    false,
		DestructiveHint: boolPtr(destructive),
		IdempotentHint:  false,
		OpenWorldHint:   boolPtr(true),
	}
}

func toolJSONResult(out map[string]any) (*mcp.CallToolResult, map[string]any, error) {
	raw, err := requests.Canonical(out)
	if err != nil {
		b, _ := json.Marshal(out)
		raw = b
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
	}, out, nil
}

func deliverToolResult(inv *Invocation, out map[string]any, err error, skipDeliver bool) (*mcp.CallToolResult, map[string]any, error) {
	if err != nil {
		var erpErr *frappe.ERPNextError
		if errors.As(err, &erpErr) {
			errMap := erpErr.AsMap()
			errMap["ok"] = false
			if inv != nil {
				for k, v := range inv.Settings.Watermark() {
					errMap[k] = v
				}
				if !skipDeliver && inv.Store != nil {
					if delivered, derr := inv.Store.Deliver(inv.Settings, errMap); derr == nil {
						return toolJSONResult(delivered)
					}
				}
			}
			return toolJSONResult(errMap)
		}
		return nil, nil, err
	}
	if !skipDeliver && inv != nil && inv.Store != nil {
		delivered, derr := inv.Store.Deliver(inv.Settings, out)
		if derr != nil {
			return nil, nil, derr
		}
		return toolJSONResult(delivered)
	}
	return toolJSONResult(out)
}

// --- Typed tool input structs (dynamic business payloads use map[string]any / any) ---

type configStatusInput struct{}

type healthCheckInput struct {
	IncludeErrorLogBaseline bool `json:"include_error_log_baseline,omitempty" jsonschema:"Include Error Log total_count and latest record baseline for zero-regression checks"`
}

type resolveDocTypeInput struct {
	Query string `json:"query" jsonschema:"Chinese or English DocType name or keyword (e.g. '质检', '销售订单', 'Sales Order')"`
	Limit int    `json:"limit,omitempty" jsonschema:"Maximum number of candidate DocTypes to return (default 10, max 50)"`
}

type docTypeSchemaInput struct {
	DocType string `json:"doctype" jsonschema:"Exact ERPNext/Frappe DocType name"`
	Query   string `json:"query,omitempty" jsonschema:"Optional keyword filter matching fieldname, English label, Chinese label_zh, or options"`
}

type docListInput struct {
	DocType      string `json:"doctype" jsonschema:"ERPNext/Frappe DocType name"`
	Parent       string `json:"parent,omitempty" jsonschema:"Parent DocType when querying a child table (routes through frappe.client.get_list)"`
	GroupBy      string `json:"group_by,omitempty" jsonschema:"Optional SQL group_by clause (routes through frappe.client.get_list)"`
	CountOnly    bool   `json:"count_only,omitempty" jsonschema:"When true, execute only a single get_count call and return total_count"`
	Fields       []any  `json:"fields,omitempty" jsonschema:"Field list to return (strings, or Frappe 16 aggregate dicts like {'COUNT':'name','as':'total'} when using group_by)"`
	Filters      any    `json:"filters,omitempty" jsonschema:"Frappe filters as JSON object or list of filter tuples"`
	OrFilters    []any  `json:"or_filters,omitempty" jsonschema:"Optional Frappe or_filters list"`
	OrderBy      string `json:"order_by,omitempty" jsonschema:"Sort order (defaults to 'name asc' when group_by is omitted)"`
	Limit        int    `json:"limit,omitempty" jsonschema:"Page size (default 20; no hidden clamp)"`
	Offset       int    `json:"offset,omitempty" jsonschema:"Pagination start offset (default 0)"`
	IncludeTotal bool   `json:"include_total,omitempty" jsonschema:"Also query total_count via get_count"`
}

type docGetInput struct {
	DocType     string   `json:"doctype" jsonschema:"ERPNext/Frappe DocType name"`
	Name        string   `json:"name" jsonschema:"Document name/ID"`
	Fields      []string `json:"fields,omitempty" jsonschema:"Optional list of top-level fieldnames to project"`
	ChildTables []string `json:"child_tables,omitempty" jsonschema:"Optional list of child table fieldnames to include when projecting"`
}

type docCreateInput struct {
	Doc             map[string]any    `json:"doc" jsonschema:"Document fields object including required 'doctype'"`
	FieldArtifacts  map[string]string `json:"field_artifacts,omitempty" jsonschema:"Map of text fieldname -> finalized artifact_id to inject and SHA-256 verify on readback"`
	ExpectedLengths map[string]int    `json:"expected_lengths,omitempty" jsonschema:"Optional RFC 6901 JSON pointer -> expected array length checks (e.g. {'/items': 3})"`
	DryRun          bool              `json:"dry_run,omitempty" jsonschema:"Prepare and freeze an immutable plan without sending the write"`
}

type docUpdateInput struct {
	DocType          string            `json:"doctype" jsonschema:"ERPNext/Frappe DocType name"`
	Name             string            `json:"name" jsonschema:"Document name/ID"`
	Fields           map[string]any    `json:"fields,omitempty" jsonschema:"Scalar or table fields to update"`
	ChildOps         []engine.ChildOp  `json:"child_ops,omitempty" jsonschema:"Row-level child table patches: append, update_by_name, or delete_by_name"`
	FieldArtifacts   map[string]string `json:"field_artifacts,omitempty" jsonschema:"Map of text fieldname -> finalized artifact_id to inject and SHA-256 verify on readback"`
	ExpectedModified string            `json:"expected_modified,omitempty" jsonschema:"Optional expected modified timestamp for optimistic locking"`
	ExpectedLengths  map[string]int    `json:"expected_lengths,omitempty" jsonschema:"Optional RFC 6901 JSON pointer -> expected array length checks (e.g. {'/items': 5})"`
	Force            bool              `json:"force,omitempty" jsonschema:"Disable automatic optimistic modified lock (default false)"`
	DryRun           bool              `json:"dry_run,omitempty" jsonschema:"Prepare and freeze an immutable plan with field_diff without sending the write"`
}

type docSubmitCancelInput struct {
	DocType string `json:"doctype" jsonschema:"ERPNext/Frappe DocType name"`
	Name    string `json:"name" jsonschema:"Document name/ID"`
	DryRun  bool   `json:"dry_run,omitempty" jsonschema:"Prepare and freeze an immutable plan without executing"`
}

type docDeleteInput struct {
	DocType          string `json:"doctype" jsonschema:"ERPNext/Frappe DocType name"`
	Name             string `json:"name" jsonschema:"Document name/ID"`
	DryRun           *bool  `json:"dry_run,omitempty" jsonschema:"Defaults to true; pass false to execute (or prepare confirmable plan under safe_mode >= 1)"`
	ExpectedModified string `json:"expected_modified,omitempty" jsonschema:"Optional expected modified timestamp precondition"`
}

type docBatchUpdateInput struct {
	Updates         []engine.BatchUpdateItem `json:"updates" jsonschema:"List of document updates (doctype, name, fields, child_ops, field_artifacts)"`
	Concurrency     int                      `json:"concurrency,omitempty" jsonschema:"Bounded pre-fetch concurrency 1..4 (default 1)"`
	ContinueOnError bool                     `json:"continue_on_error,omitempty" jsonschema:"Continue executing remaining documents on upstream error (default false)"`
	DryRun          bool                     `json:"dry_run,omitempty" jsonschema:"Prepare and freeze the batch plan without executing"`
	Label           string                   `json:"label,omitempty" jsonschema:"Human-readable description for the batch plan"`
}

type callMethodInput struct {
	Method     string         `json:"method" jsonschema:"Dotted Frappe whitelisted RPC method path"`
	Args       map[string]any `json:"args,omitempty" jsonschema:"Method arguments"`
	HTTPMethod string         `json:"http_method,omitempty" jsonschema:"HTTP verb: GET, POST, PUT, PATCH, DELETE (default POST)"`
	APIVersion string         `json:"api_version,omitempty" jsonschema:"Frappe API version: v1 or v2 (default v1)"`
	DryRun     bool           `json:"dry_run,omitempty" jsonschema:"Prepare and freeze plan without calling ERPNext"`
}

type reportRunInput struct {
	ReportName  string         `json:"report_name" jsonschema:"Frappe Query Report name"`
	Filters     map[string]any `json:"filters,omitempty" jsonschema:"Report filter key/value pairs"`
	MaxRows     int            `json:"max_rows,omitempty" jsonschema:"Maximum rows to return inline (default 50; full report saved as artifact when truncated)"`
	Offset      int            `json:"offset,omitempty" jsonschema:"Starting row offset (default 0)"`
	ColumnsOnly bool           `json:"columns_only,omitempty" jsonschema:"Return only column definitions and total_rows without row data"`
}

type apiRequestInput struct {
	Request map[string]any `json:"request" jsonschema:"RequestSpec object (method, path, params, headers, json_body, json_artifact_id, body_base64, body_artifact_id, form, files, expected_lengths, expected_modified, field_artifacts)"`
	DryRun  bool           `json:"dry_run,omitempty" jsonschema:"Prepare and freeze plan without executing"`
}

type planExecuteInput struct {
	PlanID           string `json:"plan_id" jsonschema:"Frozen plan ID returned by prepare/dry_run"`
	RequestSHA256    string `json:"request_sha256" jsonschema:"Exact SHA-256 hash of the frozen plan"`
	UserConfirmation string `json:"user_confirmation,omitempty" jsonschema:"Actual in-scope user approval text when confirmation_required is true"`
}

type resultReadInput struct {
	ArtifactID  string `json:"artifact_id" jsonschema:"Artifact or result ID to read"`
	Offset      int    `json:"offset,omitempty" jsonschema:"Starting byte offset (default 0)"`
	Limit       int    `json:"limit,omitempty" jsonschema:"Maximum bytes to return (1..32768, default 32768)"`
	JSONPointer string `json:"json_pointer,omitempty" jsonschema:"Optional RFC 6901 JSON pointer with optional array slicing (e.g. '/data[0:50]')"`
	Encoding    string `json:"encoding,omitempty" jsonschema:"Output encoding: 'utf-8' (default for text/JSON) or 'base64'"`
	DestPath    string `json:"dest_path,omitempty" jsonschema:"Optional local file path within ERPNEXT_ALLOWED_LOCAL_ROOTS to export the full selected content"`
}

type inputFromFileInput struct {
	Path     string `json:"path" jsonschema:"Local file path strictly within ERPNEXT_ALLOWED_LOCAL_ROOTS"`
	MimeType string `json:"mime_type,omitempty" jsonschema:"Optional MIME type override (auto-detected if omitted)"`
}

// Full profile extra tool inputs.
type planInspectInput struct {
	PlanID string `json:"plan_id" jsonschema:"Frozen plan ID to inspect"`
}

type planListInput struct {
	Status string `json:"status,omitempty" jsonschema:"Optional status filter (prepared, running, completed, failed, partial_failure, conflict, unknown)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Page size 1..100 (default 20)"`
	Offset int    `json:"offset,omitempty" jsonschema:"Pagination offset (default 0)"`
}

type batchPrepareInput struct {
	Requests      []map[string]any `json:"requests,omitempty" jsonschema:"Ordered array of RequestSpec objects (optional if artifact_id is supplied)"`
	ArtifactID    string           `json:"artifact_id,omitempty" jsonschema:"Optional finalized artifact ID containing a JSON array of RequestSpec objects"`
	ExpectedCount int              `json:"expected_count" jsonschema:"Expected total request count for completeness verification"`
	Label         string           `json:"label,omitempty" jsonschema:"Human-readable description for this batch plan"`
}

type inputUploadInput struct {
	Action        string `json:"action,omitempty" jsonschema:"Upload action: 'put' (default one-shot), 'begin', 'append', or 'finalize'"`
	ContentUTF8   string `json:"content_utf8,omitempty" jsonschema:"UTF-8 text content for one-shot 'put'"`
	DataBase64    string `json:"data_base64,omitempty" jsonschema:"Base64 bytes for 'put' or chunked 'append' (max 256 KiB per chunk)"`
	ExpectedBytes int    `json:"expected_bytes,omitempty" jsonschema:"Declared total byte length for 'begin'"`
	SHA256        string `json:"sha256,omitempty" jsonschema:"Lowercase 64-hex SHA-256 for 'begin'"`
	MimeType      string `json:"mime_type,omitempty" jsonschema:"MIME type (default application/json)"`
	ArtifactID    string `json:"artifact_id,omitempty" jsonschema:"Artifact ID for 'append' or 'finalize'"`
	Offset        int    `json:"offset,omitempty" jsonschema:"Byte offset for 'append'"`
}

// registerTools attaches the 18 core tools (and +4 extra tools when profile == "full").
func registerTools(srv *mcp.Server, rt *Runtime, profile string) {
	// 1. erpnext_config_status
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_config_status",
		Description: "Inspect resolved target URL, env_label, safe_mode (0/1/2), tool_profile, and isolated state DB path without contacting ERPNext.",
		Annotations: readOnlyAnnotations("Config Status"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ configStatusInput) (*mcp.CallToolResult, map[string]any, error) {
		settings, err := rt.ResolveSettings(ctx)
		if err != nil {
			return nil, nil, err
		}
		out := settings.PublicStatus()
		out["ok"] = true
		out["version"] = config.Version
		out["capabilities"] = map[string]any{
			"arbitrary_method_call":      true,
			"file_operations":            true,
			"api_versions":               "v1/v2 routes accepted; availability is decided by the target",
			"immutable_plans":            true,
			"batch_confirmation":         true,
			"child_row_patch":            true,
			"field_artifact_sha256":      true,
			"non_admin_getdoctype":       true,
			"bilingual_doctype_resolver": true,
			"complete_result_artifacts":  true,
			"ephemeral_artifact_ttl_gc":  true,
			"posting_simulation":         false,
		}
		return toolJSONResult(out)
	})

	// 2. erpnext_health_check
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_health_check",
		Description: "Verify authenticated ERPNext connectivity, logged-in user, installed app versions, and optional Error Log baseline snapshot.",
		Annotations: readOnlyAnnotations("Health Check"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in healthCheckInput) (*mcp.CallToolResult, map[string]any, error) {
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		user, err := inv.Client.GetLoggedUser(ctx)
		if err != nil {
			return deliverToolResult(inv, nil, err, false)
		}
		versions, err := inv.Client.GetVersions(ctx)
		if err != nil {
			// Non-System-Manager accounts might lack version info on some sites; don't fail health check.
			versions = map[string]any{}
		}
		out := inv.Settings.PublicStatus()
		out["ok"] = true
		out["version"] = config.Version
		out["user"] = user
		out["versions"] = versions
		if in.IncludeErrorLogBaseline {
			out["error_log_baseline"] = inv.Client.GetErrorLogBaseline(ctx)
		}
		return deliverToolResult(inv, out, nil, false)
	})

	// 3. erpnext_resolve_doctype
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_resolve_doctype",
		Description: "Fuzzy-match Chinese or English DocType names against the logged-in user's accessible DocTypes (non-admin safe) and return effective permissions.",
		Annotations: readOnlyAnnotations("Resolve DocType"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in resolveDocTypeInput) (*mcp.CallToolResult, map[string]any, error) {
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		res, err := schema.ResolveDocType(ctx, inv.Client, inv.Schema, in.Query, in.Limit)
		if err == nil {
			for k, v := range inv.Settings.Watermark() {
				res[k] = v
			}
		}
		return deliverToolResult(inv, res, err, false)
	})

	// 4. erpnext_doctype_schema
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_doctype_schema",
		Description: "Load deduplicated bilingual DocType schema via Frappe getdoctype (non-admin safe, merges Custom Field & Property Setter, includes user permissions and field can_read/can_write). Use query to filter fields.",
		Annotations: readOnlyAnnotations("DocType Schema"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in docTypeSchemaInput) (*mcp.CallToolResult, map[string]any, error) {
		if strings.TrimSpace(in.DocType) == "" {
			return nil, nil, errors.New("doctype is required")
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		sc, err := schema.LoadDocTypeSchema(ctx, inv.Client, inv.Schema, in.DocType)
		if err != nil {
			return deliverToolResult(inv, nil, err, false)
		}
		if strings.TrimSpace(in.Query) != "" {
			sc = schema.FilterSchema(sc, in.Query)
		}
		for k, v := range inv.Settings.Watermark() {
			sc[k] = v
		}
		return deliverToolResult(inv, sc, nil, false)
	})

	// 5. erpnext_doc_list
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_doc_list",
		Description: "List documents with native support for child tables (parent=), aggregations (group_by=), single-call counting (count_only=true), filters, or_filters, and pagination.",
		Annotations: readOnlyAnnotations("List Documents"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in docListInput) (*mcp.CallToolResult, map[string]any, error) {
		if strings.TrimSpace(in.DocType) == "" {
			return nil, nil, errors.New("doctype is required")
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		if in.CountOnly {
			if len(in.OrFilters) > 0 {
				return nil, nil, errors.New("count_only does not support or_filters; use frappe.desk.reportview.get_count via erpnext_call_method")
			}
			total, err := inv.Client.GetCount(ctx, in.DocType, in.Filters, in.Parent)
			if err != nil {
				return deliverToolResult(inv, nil, err, false)
			}
			out := map[string]any{
				"ok":          true,
				"doctype":     in.DocType,
				"count_only":  true,
				"total_count": total,
			}
			if in.Parent != "" {
				out["parent"] = in.Parent
			}
			for k, v := range inv.Settings.Watermark() {
				out[k] = v
			}
			return deliverToolResult(inv, out, nil, false)
		}

		limit := in.Limit
		if limit == 0 {
			limit = 20
		}
		if limit < 1 || in.Offset < 0 {
			return nil, nil, errors.New("limit must be positive and offset non-negative")
		}
		if in.IncludeTotal && len(in.OrFilters) > 0 {
			return nil, nil, errors.New("include_total cannot be combined with or_filters")
		}
		orderBy := in.OrderBy
		if orderBy == "" && in.GroupBy == "" {
			orderBy = "name asc"
		}
		var orFilters any
		if len(in.OrFilters) > 0 {
			orFilters = in.OrFilters
		}
		rows, err := inv.Client.ListDocs(ctx, frappe.ListOptions{
			DocType:   in.DocType,
			Parent:    in.Parent,
			Fields:    in.Fields,
			Filters:   in.Filters,
			OrFilters: orFilters,
			GroupBy:   in.GroupBy,
			OrderBy:   orderBy,
			Limit:     limit,
			Offset:    in.Offset,
		})
		if err != nil {
			return deliverToolResult(inv, nil, err, false)
		}

		var totalVal any
		var hasMore any
		if in.IncludeTotal && in.GroupBy == "" {
			total, err := inv.Client.GetCount(ctx, in.DocType, in.Filters, in.Parent)
			if err != nil {
				return deliverToolResult(inv, nil, err, false)
			}
			totalVal = total
			hasMore = in.Offset+len(rows) < total
		} else {
			if len(rows) < limit {
				hasMore = false
			} else {
				hasMore = nil
			}
		}
		var nextOffset any
		if hm, ok := hasMore.(bool); !ok || hm {
			nextOffset = in.Offset + len(rows)
		}
		complete := in.Offset == 0 && hasMore == false

		out := map[string]any{
			"ok":              true,
			"doctype":         in.DocType,
			"count":           len(rows),
			"page_count":      len(rows),
			"requested_limit": limit,
			"offset":          in.Offset,
			"total_count":     totalVal,
			"has_more":        hasMore,
			"next_offset":     nextOffset,
			"complete":        complete,
			"data":            rows,
			"consistency":     "Live pagination; concurrent changes may alter later pages",
		}
		if in.Parent != "" {
			out["parent"] = in.Parent
		}
		if in.GroupBy != "" {
			out["group_by"] = in.GroupBy
		}
		for k, v := range inv.Settings.Watermark() {
			out[k] = v
		}
		return deliverToolResult(inv, out, nil, false)
	})

	// 6. erpnext_doc_get
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_doc_get",
		Description: "Read a complete document by doctype and name. Optional fields and child_tables parameters project only requested fields to save context.",
		Annotations: readOnlyAnnotations("Get Document"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in docGetInput) (*mcp.CallToolResult, map[string]any, error) {
		if strings.TrimSpace(in.DocType) == "" || strings.TrimSpace(in.Name) == "" {
			return nil, nil, errors.New("doctype and name are required")
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		doc, err := inv.Client.GetDoc(ctx, in.DocType, in.Name)
		if err != nil {
			return deliverToolResult(inv, nil, err, false)
		}
		out := doc
		if len(in.Fields) > 0 || len(in.ChildTables) > 0 {
			projected := make(map[string]any)
			for _, coreKey := range []string{"doctype", "name", "docstatus", "modified"} {
				if v, ok := doc[coreKey]; ok {
					projected[coreKey] = v
				}
			}
			for _, f := range in.Fields {
				if v, ok := doc[f]; ok {
					projected[f] = v
				}
			}
			for _, ct := range in.ChildTables {
				if v, ok := doc[ct]; ok {
					projected[ct] = v
				}
			}
			var availTables []string
			for k, v := range doc {
				if _, isList := v.([]any); isList {
					availTables = append(availTables, k)
				}
			}
			projected["_projected"] = true
			if len(availTables) > 0 {
				projected["_available_child_tables"] = availTables
			}
			out = projected
		}
		return deliverToolResult(inv, out, nil, false)
	})

	// 7. erpnext_doc_create
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_doc_create",
		Description: "Create a document via native REST. Supports field_artifacts (injecting finalized local files with SHA-256 readback verification) and dry_run.",
		Annotations: writeAnnotations("Create Document", false),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in docCreateInput) (*mcp.CallToolResult, map[string]any, error) {
		dt, _ := in.Doc["doctype"].(string)
		if strings.TrimSpace(dt) == "" {
			return nil, nil, errors.New("doc.doctype is required")
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		spec := requests.RequestSpec{
			Method:          "POST",
			Path:            requests.ResourcePath(dt, ""),
			JSONBody:        in.Doc,
			JSONProvided:    true,
			ExpectedLengths: in.ExpectedLengths,
			FieldArtifacts:  in.FieldArtifacts,
		}
		res, err := inv.Engine.Request(ctx, spec, engine.RequestOptions{
			DryRun: in.DryRun,
			Label:  fmt.Sprintf("Create %s", dt),
		})
		return deliverToolResult(inv, res, err, false)
	})

	// 8. erpnext_doc_update
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_doc_update",
		Description: "Update a document with automatic optimistic modified locking (unless force=true), safe row-level child_ops (append/update_by_name/delete_by_name), field_artifacts SHA-256 readback, and field-level diff.",
		Annotations: writeAnnotations("Update Document", false),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in docUpdateInput) (*mcp.CallToolResult, map[string]any, error) {
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		res, err := inv.Engine.UpdateDoc(ctx, engine.UpdateDocOptions{
			DocType:          in.DocType,
			Name:             in.Name,
			Fields:           in.Fields,
			ChildOps:         in.ChildOps,
			FieldArtifacts:   in.FieldArtifacts,
			ExpectedModified: in.ExpectedModified,
			ExpectedLengths:  in.ExpectedLengths,
			Force:            in.Force,
			DryRun:           in.DryRun,
		})
		return deliverToolResult(inv, res, err, false)
	})

	// 9. erpnext_doc_submit
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_doc_submit",
		Description: "Submit a frozen current document via frappe.client.submit. Sensitive: may post stock or accounting ledger entries.",
		Annotations: writeAnnotations("Submit Document", true),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in docSubmitCancelInput) (*mcp.CallToolResult, map[string]any, error) {
		if strings.TrimSpace(in.DocType) == "" || strings.TrimSpace(in.Name) == "" {
			return nil, nil, errors.New("doctype and name are required")
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		doc, err := inv.Client.GetDoc(ctx, in.DocType, in.Name)
		if err != nil {
			return deliverToolResult(inv, nil, err, false)
		}
		spec := requests.RequestSpec{
			Method:       "POST",
			Path:         "/api/method/frappe.client.submit",
			JSONBody:     map[string]any{"doc": doc},
			JSONProvided: true,
		}
		res, err := inv.Engine.Request(ctx, spec, engine.RequestOptions{
			DryRun:         in.DryRun,
			Label:          fmt.Sprintf("Submit %s %s", in.DocType, in.Name),
			PrefetchedDocs: map[string]map[string]any{in.DocType + "\x00" + in.Name: doc},
		})
		return deliverToolResult(inv, res, err, false)
	})

	// 10. erpnext_doc_cancel
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_doc_cancel",
		Description: "Cancel a submitted document via frappe.client.cancel. Sensitive: may reverse ledger/stock entries.",
		Annotations: writeAnnotations("Cancel Document", true),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in docSubmitCancelInput) (*mcp.CallToolResult, map[string]any, error) {
		if strings.TrimSpace(in.DocType) == "" || strings.TrimSpace(in.Name) == "" {
			return nil, nil, errors.New("doctype and name are required")
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		spec := requests.RequestSpec{
			Method:       "POST",
			Path:         "/api/method/frappe.client.cancel",
			JSONBody:     map[string]any{"doctype": in.DocType, "name": in.Name},
			JSONProvided: true,
		}
		res, err := inv.Engine.Request(ctx, spec, engine.RequestOptions{
			DryRun: in.DryRun,
			Label:  fmt.Sprintf("Cancel %s %s", in.DocType, in.Name),
		})
		return deliverToolResult(inv, res, err, false)
	})

	// 11. erpnext_doc_delete
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_doc_delete",
		Description: "Prepare or delete a document allowed by ERPNext. Defaults to dry_run=true; requires plan confirmation under safe_mode >= 1.",
		Annotations: writeAnnotations("Delete Document", true),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in docDeleteInput) (*mcp.CallToolResult, map[string]any, error) {
		if strings.TrimSpace(in.DocType) == "" || strings.TrimSpace(in.Name) == "" {
			return nil, nil, errors.New("doctype and name are required")
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		dryRun := true
		if in.DryRun != nil {
			dryRun = *in.DryRun
		}
		spec := requests.RequestSpec{
			Method:           "DELETE",
			Path:             requests.ResourcePath(in.DocType, in.Name),
			ExpectedModified: in.ExpectedModified,
		}
		res, err := inv.Engine.Request(ctx, spec, engine.RequestOptions{
			DryRun: dryRun,
			Label:  fmt.Sprintf("Delete %s %s", in.DocType, in.Name),
		})
		return deliverToolResult(inv, res, err, false)
	})

	// 12. erpnext_doc_batch_update
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_doc_batch_update",
		Description: "Batch-update multiple documents with automatic URL encoding, bounded parallel pre-fetch (concurrency 1..4) for optimistic modified locking, child_ops, continue_on_error, and one confirmable plan.",
		Annotations: writeAnnotations("Batch Update Documents", true),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in docBatchUpdateInput) (*mcp.CallToolResult, map[string]any, error) {
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		res, err := inv.Engine.BatchUpdateDocs(ctx, engine.BatchUpdateOptions{
			Updates:         in.Updates,
			Concurrency:     in.Concurrency,
			ContinueOnError: in.ContinueOnError,
			DryRun:          in.DryRun,
			Label:           in.Label,
		})
		return deliverToolResult(inv, res, err, false)
	})

	// 13. erpnext_call_method
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_call_method",
		Description: "Call any Frappe whitelisted RPC method (v1 or v2). Known read methods bypass plans; unlisted methods are confirmable under safe_mode >= 1 without an MCP allowlist.",
		Annotations: writeAnnotations("Call Frappe Method", true),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in callMethodInput) (*mcp.CallToolResult, map[string]any, error) {
		if in.Method == "" || strings.ContainsAny(in.Method, "/?#\\") {
			return nil, nil, errors.New("method must be a dotted method name; use erpnext_api_request for other routes")
		}
		httpMethod := strings.ToUpper(strings.TrimSpace(in.HTTPMethod))
		if httpMethod == "" {
			httpMethod = "POST"
		}
		apiVer := strings.ToLower(strings.TrimSpace(in.APIVersion))
		if apiVer == "" {
			apiVer = "v1"
		}
		var path string
		switch apiVer {
		case "v1":
			path = "/api/method/" + in.Method
		case "v2":
			path = "/api/v2/method/" + in.Method
		default:
			return nil, nil, errors.New("api_version must be 'v1' or 'v2'")
		}

		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		args := in.Args
		if args == nil {
			args = map[string]any{}
		}
		spec := requests.RequestSpec{
			Method: httpMethod,
			Path:   path,
		}
		if httpMethod == "GET" {
			qp := &requests.QueryParams{AsMap: args}
			for k, v := range args {
				switch v.(type) {
				case map[string]any, []any:
					b, _ := requests.Canonical(v)
					qp.Pairs = append(qp.Pairs, requests.QueryPair{Key: k, Value: string(b)})
				default:
					qp.Pairs = append(qp.Pairs, requests.QueryPair{Key: k, Value: fmt.Sprintf("%v", v)})
				}
			}
			spec.Params = qp
		} else {
			spec.JSONBody = args
			spec.JSONProvided = true
		}
		res, err := inv.Engine.Request(ctx, spec, engine.RequestOptions{
			DryRun: in.DryRun,
			Label:  fmt.Sprintf("RPC %s", in.Method),
		})
		return deliverToolResult(inv, res, err, false)
	})

	// 14. erpnext_report_run
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_report_run",
		Description: "Run a Frappe Query Report with safe row pagination (max_rows, offset, columns_only) while retaining the full report in an ephemeral artifact when truncated.",
		Annotations: readOnlyAnnotations("Run Query Report"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in reportRunInput) (*mcp.CallToolResult, map[string]any, error) {
		if strings.TrimSpace(in.ReportName) == "" {
			return nil, nil, errors.New("report_name is required")
		}
		if in.Offset < 0 {
			return nil, nil, errors.New("offset must be non-negative")
		}
		maxRows := in.MaxRows
		if maxRows <= 0 {
			maxRows = 50
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		rawReport, err := inv.Client.RunReport(ctx, in.ReportName, in.Filters)
		if err != nil {
			return deliverToolResult(inv, nil, err, false)
		}
		allRows, _ := rawReport["result"].([]any)
		totalRows := len(allRows)

		out := map[string]any{
			"ok":          true,
			"report_name": in.ReportName,
			"columns":     rawReport["columns"],
			"total_rows":  totalRows,
			"offset":      in.Offset,
		}
		if summary, ok := rawReport["report_summary"]; ok && summary != nil {
			out["report_summary"] = summary
		}
		if msg, ok := rawReport["message"]; ok && msg != nil {
			out["message"] = msg
		}

		if in.ColumnsOnly {
			out["columns_only"] = true
			out["returned_rows"] = 0
		} else {
			start := in.Offset
			if start > totalRows {
				start = totalRows
			}
			end := start + maxRows
			if end > totalRows {
				end = totalRows
			}
			out["result"] = allRows[start:end]
			out["returned_rows"] = end - start
			out["has_more"] = end < totalRows
			if end < totalRows || start > 0 {
				if fullBytes, err := requests.Canonical(rawReport); err == nil {
					if saved, err := inv.Store.PutEphemeral(inv.Settings, fullBytes, "application/json"); err == nil {
						out["full_result_id"] = saved["artifact_id"]
						out["full_size_bytes"] = saved["size_bytes"]
					}
				}
			}
		}
		for k, v := range inv.Settings.Watermark() {
			out[k] = v
		}
		return deliverToolResult(inv, out, nil, false)
	})

	// 15. erpnext_api_request
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_api_request",
		Description: "Call any same-origin ERPNext HTTP route (v1/v2, JSON/form/multipart/binary) with unified error unwrapping and Safe Mode plan gating.",
		Annotations: writeAnnotations("Raw ERPNext HTTP Request", true),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in apiRequestInput) (*mcp.CallToolResult, map[string]any, error) {
		if in.Request == nil {
			return nil, nil, errors.New("request object is required")
		}
		raw, err := json.Marshal(in.Request)
		if err != nil {
			return nil, nil, err
		}
		spec, err := requests.DecodeRequestSpec(raw)
		if err != nil {
			return nil, nil, err
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		res, err := inv.Engine.Request(ctx, spec, engine.RequestOptions{
			DryRun: in.DryRun,
			Label:  fmt.Sprintf("%s %s", spec.Method, spec.Path),
		})
		return deliverToolResult(inv, res, err, false)
	})

	// 16. erpnext_plan_execute
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_plan_execute",
		Description: "Execute a frozen immutable plan once using its plan_id, request_sha256, and actual user approval text. Never replays running/unknown/completed plans.",
		Annotations: writeAnnotations("Execute Frozen Plan", true),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in planExecuteInput) (*mcp.CallToolResult, map[string]any, error) {
		if strings.TrimSpace(in.PlanID) == "" || strings.TrimSpace(in.RequestSHA256) == "" {
			return nil, nil, errors.New("plan_id and request_sha256 are required")
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		res, err := inv.Engine.Execute(ctx, in.PlanID, in.RequestSHA256, in.UserConfirmation)
		return deliverToolResult(inv, res, err, false)
	})

	// 17. erpnext_result_read
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_result_read",
		Description: "Read stored large results or input artifacts in UTF-8 (default) or base64 chunks up to 32768 bytes, with RFC 6901 JSON pointer + array slicing (e.g. '/data[0:50]') and optional dest_path local export.",
		Annotations: readOnlyAnnotations("Read Result Artifact"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in resultReadInput) (*mcp.CallToolResult, map[string]any, error) {
		if strings.TrimSpace(in.ArtifactID) == "" {
			return nil, nil, errors.New("artifact_id is required")
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		res, err := inv.Store.Read(inv.Settings, in.ArtifactID, state.ReadOptions{
			Offset:      in.Offset,
			Limit:       in.Limit,
			JSONPointer: in.JSONPointer,
			Encoding:    in.Encoding,
			DestPath:    in.DestPath,
		})
		// Already bounded; NEVER wrap erpnext_result_read in Deliver()!
		return deliverToolResult(inv, res, err, true)
	})

	// 18. erpnext_input_from_file
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_input_from_file",
		Description: "Ingest a local file strictly inside ERPNEXT_ALLOWED_LOCAL_ROOTS into a finalized durable artifact with auto-computed SHA-256 (bind into documents via field_artifacts or multipart files).",
		Annotations: writeAnnotations("Load Input Artifact From File", false),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in inputFromFileInput) (*mcp.CallToolResult, map[string]any, error) {
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		res, err := inv.Store.PutLocalFile(inv.Settings, in.Path, in.MimeType)
		if err == nil {
			res["ok"] = true
			for k, v := range inv.Settings.Watermark() {
				res[k] = v
			}
		}
		return deliverToolResult(inv, res, err, false)
	})

	if profile != "full" {
		return
	}

	// --- Full profile extra tools (19..22) ---

	// 19. erpnext_plan_inspect
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_plan_inspect",
		Description: "Inspect a frozen plan's status, step summaries, field diffs, execution receipt, and full request artifact.",
		Annotations: readOnlyAnnotations("Inspect Plan"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in planInspectInput) (*mcp.CallToolResult, map[string]any, error) {
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		plan, err := inv.Store.Plan(inv.Settings, in.PlanID)
		if err != nil {
			return nil, nil, err
		}
		desc := inv.Engine.Describe(plan)
		if rawPayload, err := requests.Canonical(plan.Payload); err == nil {
			if art, err := inv.Store.PutEphemeral(inv.Settings, rawPayload, "application/json"); err == nil {
				desc["request_artifact"] = art
			}
		}
		return deliverToolResult(inv, desc, nil, false)
	})

	// 20. erpnext_plan_list
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_plan_list",
		Description: "List recent plans/receipts for this target identity (useful for recovering lost plan IDs or reconciling running/unknown states).",
		Annotations: readOnlyAnnotations("List Plans"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in planListInput) (*mcp.CallToolResult, map[string]any, error) {
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		limit := in.Limit
		if limit == 0 {
			limit = 20
		}
		res, err := inv.Store.ListPlans(inv.Settings, in.Status, limit, in.Offset)
		if err == nil {
			res["ok"] = true
			for k, v := range inv.Settings.Watermark() {
				res[k] = v
			}
		}
		return deliverToolResult(inv, res, err, false)
	})

	// 21. erpnext_batch_prepare
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_batch_prepare",
		Description: "Prepare an exact ordered HTTP batch plan (from inline requests or a finalized JSON array artifact_id) with optional step response bindings.",
		Annotations: writeAnnotations("Prepare Batch Plan", true),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in batchPrepareInput) (*mcp.CallToolResult, map[string]any, error) {
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		rawItems := in.Requests
		if in.ArtifactID != "" {
			if len(rawItems) > 0 {
				return nil, nil, errors.New("provide either requests or artifact_id, not both")
			}
			raw, _, err := inv.Store.Get(inv.Settings, in.ArtifactID)
			if err != nil {
				return nil, nil, err
			}
			if err := json.Unmarshal(raw, &rawItems); err != nil {
				return nil, nil, fmt.Errorf("artifact must contain a JSON array of request objects: %w", err)
			}
		}
		specs := make([]requests.RequestSpec, 0, len(rawItems))
		for i, item := range rawItems {
			b, err := json.Marshal(item)
			if err != nil {
				return nil, nil, fmt.Errorf("requests[%d]: %w", i, err)
			}
			spec, err := requests.DecodeRequestSpec(b)
			if err != nil {
				return nil, nil, fmt.Errorf("requests[%d]: %w", i, err)
			}
			specs = append(specs, spec)
		}
		label := in.Label
		if label == "" {
			label = "ERPNext batch"
		}
		res, err := inv.Engine.Prepare(ctx, specs, engine.PrepareOptions{
			ExpectedCount: in.ExpectedCount,
			Label:         label,
		})
		return deliverToolResult(inv, res, err, false)
	})

	// 22. erpnext_input_upload
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "erpnext_input_upload",
		Description: "Store a durable input artifact via one-shot 'put' (UTF-8 or base64) or ordered chunked 'begin' / 'append' / 'finalize' with SHA-256 verification.",
		Annotations: writeAnnotations("Upload Input Artifact", false),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in inputUploadInput) (*mcp.CallToolResult, map[string]any, error) {
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, nil, err
		}
		action := strings.ToLower(strings.TrimSpace(in.Action))
		if action == "" {
			action = "put"
		}
		var res map[string]any
		switch action {
		case "put":
			var data []byte
			if in.DataBase64 != "" {
				data, err = base64.StdEncoding.DecodeString(in.DataBase64)
				if err != nil {
					return nil, nil, fmt.Errorf("invalid data_base64: %w", err)
				}
			} else {
				data = []byte(in.ContentUTF8)
			}
			res, err = inv.Store.Put(inv.Settings, data, in.MimeType)
			if err == nil {
				res["complete"] = true
			}
		case "begin":
			res, err = inv.Store.BeginUpload(inv.Settings, in.ExpectedBytes, in.SHA256, in.MimeType)
		case "append":
			res, err = inv.Store.AppendUpload(inv.Settings, in.ArtifactID, in.Offset, in.DataBase64)
		case "finalize":
			res, err = inv.Store.FinalizeUpload(inv.Settings, in.ArtifactID)
		default:
			return nil, nil, errors.New("action must be 'put', 'begin', 'append', or 'finalize'")
		}
		return deliverToolResult(inv, res, err, false)
	})
}
