package mcpserver

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/Cec1c/ERPNext-MCP/internal/requests"
	"github.com/Cec1c/ERPNext-MCP/internal/schema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func registerResourcesAndPrompts(srv *mcp.Server, rt *Runtime) {
	// Resource Template 1: erpnext://schema/{doctype}
	srv.AddResourceTemplate(&mcp.ResourceTemplate{
		Name:        "erpnext_doctype_schema_resource",
		Title:       "ERPNext DocType Schema",
		Description: "Bilingual, deduplicated, permission-aware schema for an ERPNext/Frappe DocType.",
		URITemplate: "erpnext://schema/{doctype}",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		uri := req.Params.URI
		const prefix = "erpnext://schema/"
		if !strings.HasPrefix(uri, prefix) {
			return nil, mcp.ResourceNotFoundError(uri)
		}
		rawDT := strings.TrimPrefix(uri, prefix)
		dt, err := url.PathUnescape(rawDT)
		if err != nil || strings.TrimSpace(dt) == "" {
			return nil, mcp.ResourceNotFoundError(uri)
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, err
		}
		sc, err := schema.LoadDocTypeSchema(ctx, inv.Client, inv.Schema, dt)
		if err != nil {
			return nil, err
		}
		encoded, err := requests.Canonical(sc)
		if err != nil {
			return nil, err
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{
				URI:      uri,
				MIMEType: "application/json",
				Text:     string(encoded),
			}},
		}, nil
	})

	// Resource Template 2: erpnext://{doctype}/{name}
	srv.AddResourceTemplate(&mcp.ResourceTemplate{
		Name:        "erpnext_document_resource",
		Title:       "ERPNext Document",
		Description: "Live JSON representation of an ERPNext/Frappe document by DocType and name.",
		URITemplate: "erpnext://{doctype}/{name}",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		uri := req.Params.URI
		const prefix = "erpnext://"
		if !strings.HasPrefix(uri, prefix) || strings.HasPrefix(uri, "erpnext://schema/") {
			return nil, mcp.ResourceNotFoundError(uri)
		}
		rest := strings.TrimPrefix(uri, prefix)
		rawDT, rawName, ok := strings.Cut(rest, "/")
		if !ok || rawDT == "" || rawName == "" {
			return nil, mcp.ResourceNotFoundError(uri)
		}
		dt, err1 := url.PathUnescape(rawDT)
		name, err2 := url.PathUnescape(rawName)
		if err1 != nil || err2 != nil || strings.TrimSpace(dt) == "" || strings.TrimSpace(name) == "" {
			return nil, mcp.ResourceNotFoundError(uri)
		}
		inv, err := rt.Resolve(ctx)
		if err != nil {
			return nil, err
		}
		doc, err := inv.Client.GetDoc(ctx, dt, name)
		if err != nil {
			return nil, err
		}
		encoded, err := requests.Canonical(doc)
		if err != nil {
			return nil, err
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{
				URI:      uri,
				MIMEType: "application/json",
				Text:     string(encoded),
			}},
		}, nil
	})

	// Prompt 1: inspect_document
	srv.AddPrompt(&mcp.Prompt{
		Name:        "inspect_document",
		Title:       "Inspect ERPNext Document",
		Description: "Guided read-only inspection of an ERPNext document, its schema, permissions, and key child tables.",
		Arguments: []*mcp.PromptArgument{
			{Name: "doctype", Description: "Exact or Chinese/English DocType name", Required: true},
			{Name: "name", Description: "Document ID/name to inspect", Required: true},
		},
	}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		dt := req.Params.Arguments["doctype"]
		name := req.Params.Arguments["name"]
		text := fmt.Sprintf(
			"Inspect ERPNext document %s / %s strictly read-only:\n"+
				"1. Call erpnext_config_status to verify target URL and env_label.\n"+
				"2. If %q might be localized or approximate, call erpnext_resolve_doctype(query=%q) first.\n"+
				"3. Call erpnext_doctype_schema(doctype=%q) to inspect key fields, child_tables, and effective user permissions.\n"+
				"4. Call erpnext_doc_get(doctype=%q, name=%q) — use fields/child_tables projection for large documents.\n"+
				"5. Summarize document status (docstatus, workflow_state, modified), key links, and child table counts clearly.",
			dt, name, dt, dt, dt, dt, name,
		)
		return &mcp.GetPromptResult{
			Description: "Read-only document inspection checklist",
			Messages: []*mcp.PromptMessage{{
				Role:    "user",
				Content: &mcp.TextContent{Text: text},
			}},
		}, nil
	})

	// Prompt 2: safe_change_checklist
	srv.AddPrompt(&mcp.Prompt{
		Name:        "safe_change_checklist",
		Title:       "Safe Change Checklist",
		Description: "Pre-flight safety checklist before modifying, submitting, cancelling, or deleting ERPNext records.",
		Arguments: []*mcp.PromptArgument{
			{Name: "doctype", Description: "Target DocType", Required: true},
			{Name: "operation", Description: "Operation type (create, update, submit, cancel, delete, batch)", Required: true},
			{Name: "summary", Description: "Short description of intended change", Required: false},
		},
	}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		dt := req.Params.Arguments["doctype"]
		op := req.Params.Arguments["operation"]
		summary := req.Params.Arguments["summary"]
		text := fmt.Sprintf(
			"Follow this Safe Change Checklist before executing %s on %s (%s):\n"+
				"1. Call erpnext_health_check(include_error_log_baseline=true) to confirm target, env_label, safe_mode, and record the pre-change Error Log count.\n"+
				"2. Inspect current state and field permissions via erpnext_doctype_schema(doctype=%q).\n"+
				"3. For child table edits, ALWAYS prefer erpnext_doc_update(..., child_ops=[...]) over replacing the entire table.\n"+
				"4. For long scripts/HTML/CSS, load from local file via erpnext_input_from_file and bind via field_artifacts so readback checks SHA-256.\n"+
				"5. Run with dry_run=true first, review field_diff, child_table_changes, target, and env_label with the user, then execute via erpnext_plan_execute once approved.\n"+
				"6. Verify readback (verified=true, fields_verified=true) and re-check Error Log delta == +0. Never retry an 'unknown' plan without reconciling upstream state.",
			op, dt, summary, dt,
		)
		return &mcp.GetPromptResult{
			Description: "ERPNext Safe Change execution checklist",
			Messages: []*mcp.PromptMessage{{
				Role:    "user",
				Content: &mcp.TextContent{Text: text},
			}},
		}, nil
	})

	// Prompt 3: troubleshoot_permission_403
	srv.AddPrompt(&mcp.Prompt{
		Name:        "troubleshoot_permission_403",
		Title:       "Troubleshoot HTTP 403",
		Description: "Diagnose Frappe HTTP 403 errors accurately without falsely concluding that the user has no access.",
		Arguments: []*mcp.PromptArgument{
			{Name: "doctype", Description: "DocType name that returned 403", Required: true},
			{Name: "error_message", Description: "Observed error_summary, error_kind, or server message", Required: false},
		},
	}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		dt := req.Params.Arguments["doctype"]
		errMsg := req.Params.Arguments["error_message"]
		text := fmt.Sprintf(
			"Troubleshoot HTTP 403 on DocType %q (observed error: %q). Do NOT immediately assume the user has no access:\n"+
				"1. Check error_kind returned by ERPNext-MCP:\n"+
				"   - 'doctype_not_found_or_misspelled': Frappe returns 403 for unknown DocTypes to non-admins. Call erpnext_resolve_doctype(query=%q) to find the exact English DocType name.\n"+
				"   - 'field_not_permitted': Only one requested field is restricted or misspelled. Call erpnext_doctype_schema(doctype=%q) and retry using fields with can_read=true.\n"+
				"   - 'child_table_requires_parent': Child tables cannot be queried directly via /api/resource. Retry using erpnext_doc_list(doctype=%q, parent='<ParentDocType>').\n"+
				"   - 'permission_denied': Inspect effective_permissions from erpnext_doctype_schema(doctype=%q) to report exactly which actions (read/write/create/submit/cancel/delete) are granted vs denied.\n"+
				"2. Never query system tables (DocType, Custom Field, Property Setter) directly for non-System-Manager users; always use erpnext_doctype_schema instead.",
			dt, errMsg, dt, dt, dt, dt,
		)
		return &mcp.GetPromptResult{
			Description: "Frappe HTTP 403 semantic triage playbook",
			Messages: []*mcp.PromptMessage{{
				Role:    "user",
				Content: &mcp.TextContent{Text: text},
			}},
		}, nil
	})
}
