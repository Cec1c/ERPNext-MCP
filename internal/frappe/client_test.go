package frappe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/requests"
	"github.com/Cec1c/ERPNext-MCP/internal/state"
)

func TestSendUnwrapsErrorsEvenOnLargeBodiesAndTriage403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "sid=secret-cookie")
		switch r.URL.Path {
		case "/api/resource/Task/LARGE-ERR":
			// >4KB body exceeding tiny inline_result_bytes=1024.
			w.WriteHeader(http.StatusExpectationFailed)
			nestedMsg, _ := json.Marshal(map[string]any{
				"message":         "Stock qty insufficient for item A",
				"raise_exception": 1,
			})
			warnMsg, _ := json.Marshal(map[string]any{
				"message":         "Reorder level reached",
				"raise_exception": 0,
			})
			arr, _ := json.Marshal([]string{string(nestedMsg), string(warnMsg)})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"exc_type":         "ValidationError",
				"exception":        "frappe.exceptions.ValidationError: Stock qty insufficient",
				"_server_messages": string(arr),
				"exc":              strings.Repeat("traceback line\n", 300),
			})
		case "/api/resource/Sales Order":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"exc_type":  "PermissionError",
				"exception": "frappe.exceptions.PermissionError: Field not permitted in query: secret_margin",
			})
		case "/api/resource/Sales Order Item":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"exc_type":  "PermissionError",
				"exception": "Insufficient Permission for Sales Order Item",
			})
		case "/api/resource/Sales Ordr":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"exc_type":  "PermissionError",
				"exception": "Insufficient Permission for Sales Ordr",
			})
		case "/api/resource/Redirect":
			w.Header().Set("Location", "https://evil.example/steal")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": []any{map[string]any{"name": "ROW-1"}}})
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	settings, err := config.LoadFromMap(map[string]string{
		"ERPNEXT_URL":                 srv.URL,
		"ERPNEXT_API_KEY":             "k",
		"ERPNEXT_API_SECRET":          "s",
		"ERPNEXT_ENV_LABEL":           "test",
		"ERPNEXT_STATE_DIR":           dir,
		"ERPNEXT_INLINE_RESULT_BYTES": "1024",
	}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(settings)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	pool := NewClientPool()
	defer pool.Close()
	pool.SetTriageEnricher(func(_ context.Context, _ *Client, tctx TriageContext) TriageEnrichment {
		switch tctx.DocType {
		case "Sales Order Item":
			exists := true
			return TriageEnrichment{IsChildTable: true, ParentDocTypes: []string{"Sales Order"}, DocTypeExists: &exists}
		case "Sales Ordr":
			exists := false
			return TriageEnrichment{
				DocTypeExists: &exists,
				Candidates:    []map[string]any{{"doctype": "Sales Order", "label_zh": "销售订单"}},
			}
		default:
			return TriageEnrichment{}
		}
	})

	client1 := pool.For(settings)
	client2 := pool.For(settings)
	if client1 != client2 {
		t.Fatal("expected ClientPool to reuse persistent client for identical Identity")
	}

	ctx := context.Background()

	// 1. Large error body STILL unwraps inline error_summary/errors/warnings and strips Set-Cookie!
	res, err := client1.Send(ctx, requests.RequestSpec{Method: "PUT", Path: "/api/resource/Task/LARGE-ERR", JSONBody: map[string]any{"x": 1}, JSONProvided: true}, st)
	if err != nil {
		t.Fatal(err)
	}
	if res["ok"] != false || res["http_status"] != 417 {
		t.Fatalf("expected ok=false 417, got %+v", res)
	}
	if _, hasInlineData := res["data"]; hasInlineData {
		t.Fatal("oversized body should not inline raw data")
	}
	if !strings.Contains(res["error_summary"].(string), "Stock qty insufficient") {
		t.Fatalf("expected unwrapped error_summary inline, got %v", res["error_summary"])
	}
	if res["exception_type"] != "ValidationError" {
		t.Fatalf("expected ValidationError, got %v", res["exception_type"])
	}
	if len(res["warnings"].([]map[string]any)) != 1 {
		t.Fatalf("expected 1 warning, got %+v", res["warnings"])
	}
	if hdrs := res["headers"].(map[string]string); hdrs["set-cookie"] != "" {
		t.Fatal("Set-Cookie header must be stripped")
	}

	// 2. 403 triage: field_not_permitted.
	_, err = client1.ListDocs(ctx, ListOptions{DocType: "Sales Order", Fields: []any{"secret_margin"}, Limit: 5})
	erpErr, ok := err.(*ERPNextError)
	if !ok || erpErr.ErrorKind != ErrorKindFieldNotPermitted || !strings.Contains(erpErr.Hint, "secret_margin") {
		t.Fatalf("expected field_not_permitted triage mentioning secret_margin, got %+v", err)
	}

	// 3. 403 triage: child_table_requires_parent.
	_, err = client1.ListDocs(ctx, ListOptions{DocType: "Sales Order Item", Limit: 5})
	erpErr, ok = err.(*ERPNextError)
	if !ok || erpErr.ErrorKind != ErrorKindChildTableRequiresParent || !strings.Contains(erpErr.Hint, "Sales Order") {
		t.Fatalf("expected child_table_requires_parent suggesting Sales Order, got %+v", err)
	}

	// 4. 403 triage: doctype_not_found_or_misspelled with fuzzy candidate.
	_, err = client1.ListDocs(ctx, ListOptions{DocType: "Sales Ordr", Limit: 5})
	erpErr, ok = err.(*ERPNextError)
	if !ok || erpErr.ErrorKind != ErrorKindDocTypeNotFound || len(erpErr.Candidates) != 1 {
		t.Fatalf("expected doctype_not_found_or_misspelled with candidates, got %+v", err)
	}

	// 5. Redirect is NOT followed.
	redir, err := client1.Send(ctx, requests.RequestSpec{Method: "GET", Path: "/api/resource/Redirect"}, st)
	if err != nil || redir["http_status"] != 302 {
		t.Fatalf("expected raw 302 without following redirect, got %+v err=%v", redir, err)
	}
}
