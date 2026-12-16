package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func startMockFrappeForMCP(t *testing.T, lastAuth *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if lastAuth != nil {
			*lastAuth = r.Header.Get("Authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/method/frappe.auth.get_logged_user":
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "test.user@example.com"})
		case "/api/method/frappe.utils.change_log.get_versions":
			_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"frappe": map[string]any{"version": "16.32.0"}}})
		case "/api/method/frappe.client.get_count":
			dt := r.URL.Query().Get("doctype")
			if dt == "Error Log" {
				_ = json.NewEncoder(w).Encode(map[string]any{"message": 7})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"message": 42})
		case "/api/resource/Error Log":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"name": "ERR-1", "creation": "2026-12-16", "method": "bg"}}})
		case "/api/method/frappe.desk.form.load.getdoctype":
			dt := r.URL.Query().Get("doctype")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"__messages": map[string]any{"Sales Order": "销售订单", "Customer": "客户"},
				"docs": []any{map[string]any{
					"name": dt, "module": "Selling",
					"fields": []any{
						map[string]any{"fieldname": "customer", "label": "Customer", "fieldtype": "Link", "options": "Customer", "reqd": 1},
						map[string]any{"fieldname": "items", "label": "Items", "fieldtype": "Table", "options": "Sales Order Item"},
					},
				}},
			})
		case "/api/method/frappe.desk.search.search_link":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": []any{map[string]any{"value": "Quality Inspection", "label": "质检单", "description": "库存"}},
			})
		case "/api/method/frappe.client.get_list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": []any{map[string]any{"status": "Draft", "total": 5}},
			})
		case "/api/resource/Sales Order/SO-0001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"doctype": "Sales Order", "name": "SO-0001", "docstatus": 0, "modified": "2026-12-16 01:00:00",
					"customer": "CUST-1", "grand_total": 999.5,
					"items": []any{map[string]any{"name": "row-1", "item_code": "ITEM-1", "qty": 3}},
				},
			})
		case "/api/method/frappe.desk.query_report.run":
			rows := make([]any, 80)
			for i := range rows {
				rows[i] = map[string]any{"idx": i, "item": "ITEM"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": map[string]any{
					"columns": []any{map[string]any{"fieldname": "item", "label": "Item"}},
					"result":  rows,
				},
			})
		case "/api/method/custom.action":
			_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"done": true}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"name": "DOC-1"}}})
		}
	}))
}

func callJSONTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool(%s) transport error: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("CallTool(%s) returned IsError=true: %+v", name, res.Content)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent from %s", name)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		t.Fatalf("decode JSON from %s: %v (raw=%s)", name, err, tc.Text)
	}
	return out
}

func TestMCPCoreAndFullProfilesResourcesPromptsAndInMemoryE2E(t *testing.T) {
	frappeSrv := startMockFrappeForMCP(t, nil)
	defer frappeSrv.Close()

	dir := t.TempDir()
	settings, err := config.LoadFromMap(map[string]string{
		"ERPNEXT_URL":                 frappeSrv.URL,
		"ERPNEXT_API_KEY":             "k",
		"ERPNEXT_API_SECRET":          "s",
		"ERPNEXT_ENV_LABEL":           "test",
		"safe_mode":                   "1",
		"ERPNEXT_STATE_DIR":           dir,
		"ERPNEXT_ALLOWED_LOCAL_ROOTS": dir,
		"ERPNEXT_INLINE_RESULT_BYTES": "4096",
	}, "", 0)
	if err != nil {
		t.Fatal(err)
	}

	// Verify full profile registers 22 tools vs core profile 18 tools.
	rtFull := NewRuntime(config.NewStaticManager(settings))
	defer rtFull.Close()
	srvFull := NewServer(rtFull, "full")
	t1, t2 := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ssFull, err := srvFull.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ssFull.Close()
	clFull := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	csFull, err := clFull.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer csFull.Close()
	fullTools, err := csFull.ListTools(ctx, nil)
	if err != nil || len(fullTools.Tools) != 22 {
		t.Fatalf("expected 22 tools in full profile, got %d err=%v", len(fullTools.Tools), err)
	}

	// Core profile full E2E.
	rt := NewRuntime(config.NewStaticManager(settings))
	defer rt.Close()
	srv := NewServer(rt, "core")
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil || len(toolsRes.Tools) != 18 {
		t.Fatalf("expected 18 tools in core profile, got %d err=%v", len(toolsRes.Tools), err)
	}

	// 1. config_status + health_check with error_log_baseline.
	cfgOut := callJSONTool(t, session, "erpnext_config_status", map[string]any{})
	if cfgOut["version"] != config.Version || cfgOut["env_label"] != "test" {
		t.Fatalf("unexpected config_status: %+v", cfgOut)
	}
	healthOut := callJSONTool(t, session, "erpnext_health_check", map[string]any{"include_error_log_baseline": true})
	if healthOut["error_log_baseline"].(map[string]any)["total_count"] != float64(7) {
		t.Fatalf("expected error_log_baseline total_count=7, got %+v", healthOut)
	}

	// 2. resolve_doctype + doctype_schema(query).
	resDT := callJSONTool(t, session, "erpnext_resolve_doctype", map[string]any{"query": "质检"})
	if resDT["count"].(float64) < 1 {
		t.Fatalf("expected resolve_doctype match for '质检': %+v", resDT)
	}
	scOut := callJSONTool(t, session, "erpnext_doctype_schema", map[string]any{"doctype": "Sales Order", "query": "客户"})
	if scOut["matched_field_count"] != float64(1) {
		t.Fatalf("expected 1 filtered field for '客户', got %+v", scOut)
	}

	// 3. doc_list count_only + group_by + doc_get projection.
	cntOut := callJSONTool(t, session, "erpnext_doc_list", map[string]any{"doctype": "Sales Order", "count_only": true})
	if cntOut["total_count"] != float64(42) {
		t.Fatalf("expected count_only=42, got %+v", cntOut)
	}
	grpOut := callJSONTool(t, session, "erpnext_doc_list", map[string]any{
		"doctype": "Sales Order", "group_by": "status", "fields": []any{"status", map[string]any{"COUNT": "name", "as": "total"}},
	})
	if grpOut["count"] != float64(1) {
		t.Fatalf("expected 1 grouped row, got %+v", grpOut)
	}
	docOut := callJSONTool(t, session, "erpnext_doc_get", map[string]any{
		"doctype": "Sales Order", "name": "SO-0001", "fields": []any{"customer"},
	})
	if docOut["_projected"] != true || docOut["customer"] != "CUST-1" {
		t.Fatalf("unexpected projected doc_get: %+v", docOut)
	}
	if _, hasGrandTotal := docOut["grand_total"]; hasGrandTotal {
		t.Fatal("unrequested field grand_total should have been projected out")
	}

	// 4. report_run truncation + full_result_id + result_read UTF-8 slice (never recursively wrapped!).
	repOut := callJSONTool(t, session, "erpnext_report_run", map[string]any{"report_name": "Stock Balance", "max_rows": 5})
	if repOut["total_rows"] != float64(80) || repOut["returned_rows"] != float64(5) || repOut["full_result_id"] == nil {
		t.Fatalf("unexpected paginated report_run: %+v", repOut)
	}
	chunkOut := callJSONTool(t, session, "erpnext_result_read", map[string]any{
		"artifact_id": repOut["full_result_id"].(string), "json_pointer": "/result[0:3]", "encoding": "utf-8",
	})
	if chunkOut["encoding"] != "utf-8" || !strings.Contains(chunkOut["data"].(string), `"idx":2`) {
		t.Fatalf("unexpected result_read slice: %+v", chunkOut)
	}
	if _, wrapped := chunkOut["result_id"]; wrapped {
		t.Fatal("erpnext_result_read must never be re-wrapped in a result artifact")
	}

	// 5. input_from_file + api_request dry_run + plan_execute confirmation flow.
	tmpFile := filepath.Join(dir, "payload.txt")
	if err := os.WriteFile(tmpFile, []byte("hello erpnext"), 0o600); err != nil {
		t.Fatal(err)
	}
	fileOut := callJSONTool(t, session, "erpnext_input_from_file", map[string]any{"path": tmpFile})
	if fileOut["complete"] != true || fileOut["artifact_id"] == "" {
		t.Fatalf("unexpected input_from_file output: %+v", fileOut)
	}
	planOut := callJSONTool(t, session, "erpnext_api_request", map[string]any{
		"request": map[string]any{"method": "POST", "path": "/api/method/custom.action", "json_body": map[string]any{"ok": true}},
		"dry_run": true,
	})
	if planOut["confirmation_required"] != true {
		t.Fatalf("expected confirmation_required=true, got %+v", planOut)
	}
	execOut := callJSONTool(t, session, "erpnext_plan_execute", map[string]any{
		"plan_id":           planOut["plan_id"].(string),
		"request_sha256":    planOut["request_sha256"].(string),
		"user_confirmation": "Approved in E2E test",
	})
	if execOut["status"] != "completed" {
		t.Fatalf("expected completed execution, got %+v", execOut)
	}

	// 6. MCP Resources E2E.
	rSchema, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "erpnext://schema/Sales%20Order"})
	if err != nil || len(rSchema.Contents) != 1 || !strings.Contains(rSchema.Contents[0].Text, `"销售订单"`) {
		t.Fatalf("ReadResource schema failed: %+v err=%v", rSchema, err)
	}
	rDoc, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "erpnext://Sales%20Order/SO-0001"})
	if err != nil || len(rDoc.Contents) != 1 || !strings.Contains(rDoc.Contents[0].Text, `"CUST-1"`) {
		t.Fatalf("ReadResource doc failed: %+v err=%v", rDoc, err)
	}

	// 7. MCP Prompts E2E.
	promptsRes, err := session.ListPrompts(ctx, nil)
	if err != nil || len(promptsRes.Prompts) != 3 {
		t.Fatalf("expected 3 prompts, got %d err=%v", len(promptsRes.Prompts), err)
	}
	pRes, err := session.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      "troubleshoot_permission_403",
		Arguments: map[string]string{"doctype": "Sales Order Item", "error_message": "403"},
	})
	if err != nil || len(pRes.Messages) != 1 {
		t.Fatalf("GetPrompt failed: %+v err=%v", pRes, err)
	}
}

func TestStreamableHTTPE2EWithHeaderAuthPassThrough(t *testing.T) {
	var seenAuth string
	frappeSrv := startMockFrappeForMCP(t, &seenAuth)
	defer frappeSrv.Close()

	dir := t.TempDir()
	settings, err := config.LoadFromMap(map[string]string{
		"ERPNEXT_URL":       frappeSrv.URL,
		"ERPNEXT_API_KEY":   "envkey",
		"ERPNEXT_API_SECRET": "envsec",
		"ERPNEXT_STATE_DIR": dir,
	}, "", 0)
	if err != nil {
		t.Fatal(err)
	}

	rt := NewRuntime(config.NewStaticManager(settings))
	defer rt.Close()
	srv := NewServer(rt, "core")
	httpSrv := httptest.NewServer(NewStreamableHTTPHandler(srv, &mcp.StreamableHTTPOptions{}))
	defer httpSrv.Close()

	// Custom HTTP transport injecting caller's Bearer token to verify header pass-through!
	rtClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			cloned.Header.Set("Authorization", "Bearer streamable-caller-token")
			return http.DefaultTransport.RoundTrip(cloned)
		}),
	}

	ctx := context.Background()
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "http-e2e", Version: "1.0.0"}, nil)
	session, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             httpSrv.URL,
		HTTPClient:           rtClient,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("Streamable HTTP connect failed: %v", err)
	}
	defer session.Close()

	out := callJSONTool(t, session, "erpnext_health_check", map[string]any{})
	if out["ok"] != true || out["user"] != "test.user@example.com" {
		t.Fatalf("Streamable HTTP health_check failed: %+v", out)
	}
	if seenAuth != "Bearer streamable-caller-token" {
		t.Fatalf("expected Bearer pass-through to Frappe, got %q", seenAuth)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
