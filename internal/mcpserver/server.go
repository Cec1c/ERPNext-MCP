package mcpserver

import (
	"net/http"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const serverInstructions = "ERPNext/Frappe MCP v1.0 API bridge. No MCP DocType/method allowlist — ERPNext permissions remain authoritative. " +
	"safe_mode=0 executes directly (still applying optimistic modified locking on updates unless force=true); " +
	"safe_mode=1 requires plan confirmation on sensitive ops/delete/submit/cancel/batches/unknown RPCs; " +
	"safe_mode=2 requires plan confirmation on all writes. " +
	"For non-System-Manager users, use erpnext_resolve_doctype and erpnext_doctype_schema (backed by frappe.desk.form.load.getdoctype) instead of querying DocType/Custom Field directly. " +
	"When confirmation_required is true, show target, env_label, field_diff, and findings to the user once, then call erpnext_plan_execute with plan_id, request_sha256, and actual user approval text. " +
	"Never retry running/unknown plans without reconciling upstream state. Use erpnext_result_read (UTF-8 default, JSON pointer + array slicing '/data[0:50]', or dest_path export) for large artifacts."

// NewServer constructs an MCP *mcp.Server registered with the configured tool profile ("core" or "full"),
// MCP Resource Templates, and MCP Prompts.
func NewServer(rt *Runtime, profile string) *mcp.Server {
	if profile != "full" {
		profile = "core"
	}
	srv := mcp.NewServer(
		&mcp.Implementation{
			Name:    "erpnext-mcp",
			Title:   "ERPNext MCP",
			Version: config.Version,
		},
		&mcp.ServerOptions{
			Instructions: serverInstructions,
		},
	)
	registerTools(srv, rt, profile)
	registerResourcesAndPrompts(srv, rt)
	return srv
}

// NewStreamableHTTPHandler builds an http.Handler serving the MCP Streamable HTTP transport
// with optional per-request Authorization / X-Frappe-Site-Name header pass-through.
func NewStreamableHTTPHandler(srv *mcp.Server, opts *mcp.StreamableHTTPOptions) http.Handler {
	base := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, opts)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := WithHTTPRequestAuth(r.Context(), r)
		base.ServeHTTP(w, r.WithContext(ctx))
	})
}
