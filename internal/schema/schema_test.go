package schema

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/frappe"
)

func TestNonAdminGetDocTypeBilingualPermissionsAndTargetedInvalidation(t *testing.T) {
	var systemTableHits int32
	var getDocTypeHits int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/resource/DocType/Sales Order", "/api/resource/Custom Field", "/api/resource/Property Setter":
			// Non-System-Manager user MUST NEVER hit these system tables when getdoctype succeeds!
			atomic.AddInt32(&systemTableHits, 1)
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"exc_type": "PermissionError", "exception": "No permission for DocType"})
		case "/api/method/frappe.auth.get_logged_user":
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "sales.rep@example.com"})
		case "/api/method/frappe.client.get_list":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["doctype"] == "Has Role" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"message": []any{map[string]any{"role": "Sales User"}},
				})
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"exc_type": "PermissionError"})
		case "/api/method/frappe.desk.form.load.getdoctype":
			atomic.AddInt32(&getDocTypeHits, 1)
			dt := r.URL.Query().Get("doctype")
			if dt == "Sales Order" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"__messages": map[string]any{
						"Sales Order":    "销售订单",
						"Customer":       "客户",
						"Margin Amount":  "毛利金额",
						"Custom Remarks": "定制备注",
					},
					"docs": []any{
						map[string]any{
							"name":           "Sales Order",
							"module":         "Selling",
							"is_submittable": 1,
							"permissions": []any{
								map[string]any{"role": "Sales User", "permlevel": 0, "read": 1, "write": 1, "create": 1, "submit": 0, "delete": 0},
								map[string]any{"role": "Sales Manager", "permlevel": 1, "read": 1, "write": 1},
							},
							"fields": []any{
								map[string]any{"fieldname": "sec1", "fieldtype": "Section Break", "label": "Basic"},
								map[string]any{"fieldname": "customer", "label": "Customer", "fieldtype": "Link", "options": "Customer", "reqd": 1, "permlevel": 0},
								map[string]any{"fieldname": "order_type", "label": "Order Type", "fieldtype": "Select", "options": "Sales\nMaintenance", "permlevel": 0},
								map[string]any{"fieldname": "margin_amt", "label": "Margin Amount", "fieldtype": "Currency", "permlevel": 1},
								map[string]any{"fieldname": "custom_remarks", "label": "Custom Remarks", "fieldtype": "Small Text", "default": "from property setter"},
								map[string]any{"fieldname": "items", "label": "Items", "fieldtype": "Table", "options": "Sales Order Item"},
							},
						},
						map[string]any{
							"name":    "Sales Order Item",
							"module":  "Selling",
							"istable": 1,
							"fields": []any{
								map[string]any{"fieldname": "item_code", "label": "Item Code", "fieldtype": "Link", "options": "Item", "reqd": 1},
							},
						},
					},
				})
				return
			}
			if dt == "Item" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"docs": []any{
						map[string]any{
							"name":   "Item",
							"module": "Stock",
							"fields": []any{map[string]any{"fieldname": "item_code", "label": "Item Code", "fieldtype": "Data", "reqd": 1}},
						},
					},
				})
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"exc_type": "PermissionError"})
		case "/api/method/frappe.desk.search.search_link":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": []any{
					map[string]any{"value": "Quality Inspection", "label": "质检单", "description": "库存"},
					map[string]any{"value": "Sales Order", "label": "销售订单", "description": "销售"},
				},
			})
		default:
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"exc_type": "PermissionError"})
		}
	}))
	defer srv.Close()

	settings, err := config.LoadFromMap(map[string]string{
		"ERPNEXT_URL":        srv.URL,
		"ERPNEXT_API_KEY":    "k",
		"ERPNEXT_API_SECRET": "s",
		"ERPNEXT_STATE_DIR":  t.TempDir(),
	}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	client := frappe.NewClient(settings)
	defer client.Close()
	cache := NewCache()

	ctx := context.Background()
	sc, err := LoadDocTypeSchema(ctx, client, cache, "Sales Order")
	if err != nil {
		t.Fatalf("LoadDocTypeSchema failed for non-admin user: %v", err)
	}
	if atomic.LoadInt32(&systemTableHits) != 0 {
		t.Fatalf("expected 0 hits to system DocType/Custom Field tables, got %d", systemTableHits)
	}
	if sc["schema_source"] != "getdoctype" || sc["label_zh"] != "销售订单" {
		t.Fatalf("unexpected schema source/label_zh: %+v", sc)
	}
	// Deduplicated link_fields should be string names only, not full field copies.
	links, ok := sc["link_fields"].([]string)
	if !ok || len(links) != 1 || links[0] != "customer" {
		t.Fatalf("expected compact string link_fields=[customer], got %#v", sc["link_fields"])
	}
	// Layout breaks excluded; permlevel=1 field has can_read=false for Sales User!
	fields := sc["fields"].([]map[string]any)
	if len(fields) != 5 {
		t.Fatalf("expected 5 data fields (Section Break excluded), got %d", len(fields))
	}
	perms := sc["permissions"].(map[string]any)
	if perms["read"] != true || perms["write"] != true || perms["submit"] != false || perms["delete"] != false {
		t.Fatalf("unexpected effective Sales User permissions: %+v", perms)
	}
	for _, f := range fields {
		if f["fieldname"] == "margin_amt" {
			if f["can_read"] != false || f["can_write"] != false {
				t.Fatalf("permlevel=1 field must not be readable/writable by Sales User: %+v", f)
			}
		}
		if f["fieldname"] == "customer" {
			if f["label_zh"] != "客户" || f["can_read"] != true || f["can_write"] != true {
				t.Fatalf("expected bilingual readable customer field: %+v", f)
			}
		}
	}

	// Child->parent relationship recorded automatically from getdoctype!
	parents := cache.ParentDocTypesFor(settings, "Sales Order Item")
	if len(parents) != 1 || parents[0] != "Sales Order" {
		t.Fatalf("expected Sales Order parent recorded for Sales Order Item, got %v", parents)
	}

	// Keyword filter matches Chinese label_zh.
	filtered := FilterSchema(sc, "毛利")
	if filtered["matched_field_count"] != 1 {
		t.Fatalf("expected 1 match for '毛利', got %+v", filtered)
	}

	// ResolveDocType matches Chinese query using non-admin search_link label.
	resolved, err := ResolveDocType(ctx, client, cache, "质检", 5)
	if err != nil {
		t.Fatalf("ResolveDocType failed: %v", err)
	}
	matches := resolved["matches"].([]map[string]any)
	if len(matches) == 0 || matches[0]["doctype"] != "Quality Inspection" {
		t.Fatalf("expected Quality Inspection top match for '质检', got %+v", matches)
	}

	// Targeted cache invalidation: writing Sales Order does NOT evict cached Item!
	if _, err := LoadDocTypeSchema(ctx, client, cache, "Item"); err != nil {
		t.Fatal(err)
	}
	hitsBefore := atomic.LoadInt32(&getDocTypeHits)
	cache.InvalidateAfterWrite(settings, "Sales Order")
	if _, err := LoadDocTypeSchema(ctx, client, cache, "Item"); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&getDocTypeHits) != hitsBefore {
		t.Fatal("writing Sales Order must not evict cached Item schema")
	}
	// Writing Property Setter DOES flush all target schemas.
	cache.InvalidateAfterWrite(settings, "Property Setter")
	if _, err := LoadDocTypeSchema(ctx, client, cache, "Item"); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&getDocTypeHits) != hitsBefore+1 {
		t.Fatal("writing Property Setter must flush target schema cache")
	}
}
