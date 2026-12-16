package requests

import (
	"strings"
	"testing"
)

func TestSameOriginAndManagedHeaders(t *testing.T) {
	badPaths := []string{
		"https://other.example/api",
		"//other.example/api",
		"/api/../private",
		"/%252e%252e/private",
		"/\\other.example",
		"/api?cmd=delete",
		"/api#frag",
	}
	for _, p := range badPaths {
		spec := RequestSpec{Method: "POST", Path: p}
		if err := spec.Validate(); err == nil {
			t.Fatalf("expected path %q to be rejected", p)
		}
	}

	for _, hdr := range []string{"Authorization", "Host", "Cookie", "Content-Length", "X-Frappe-Site-Name"} {
		spec := RequestSpec{Method: "POST", Path: "/api/method/x", Headers: map[string]string{hdr: "bad"}}
		if err := spec.Validate(); err == nil {
			t.Fatalf("expected managed header %q to be rejected", hdr)
		}
	}
}

func TestStrictDecodeRejectsUnknownFieldsAndPreservesNullBody(t *testing.T) {
	if _, err := DecodeRequestSpec([]byte(`{"method":"POST","path":"/api/method/x","risk":"read"}`)); err == nil {
		t.Fatal("expected unknown field 'risk' to be rejected")
	}
	if _, err := DecodeRequestSpec([]byte(`{"method":"POST","path":"/api/method/x","json_body":{},"form":{}}`)); err == nil {
		t.Fatal("expected ambiguous body encoding to be rejected")
	}
	if _, err := DecodeRequestSpec([]byte(`{"method":"POST","path":"/api/resource/Task","expected_lengths":{"items":2}}`)); err == nil || !strings.Contains(err.Error(), "'/items'") {
		t.Fatalf("expected RFC 6901 example hint in expected_lengths error, got: %v", err)
	}
	spec, err := DecodeRequestSpec([]byte(`{"method":"POST","path":"/api/method/x","json_body":null}`))
	if err != nil {
		t.Fatalf("explicit json_body:null should succeed: %v", err)
	}
	if !spec.JSONProvided || spec.JSONBody != nil {
		t.Fatalf("expected JSONProvided=true and JSONBody=nil, got %+v", spec)
	}
}

func TestPointerAndArraySlicing(t *testing.T) {
	doc := map[string]any{
		"data": []any{
			map[string]any{"name": "A"},
			map[string]any{"name": "B"},
			map[string]any{"name": "C"},
			map[string]any{"name": "D"},
		},
	}
	sliced, err := Pointer(doc, "/data[1:3]")
	if err != nil {
		t.Fatalf("Pointer slice failed: %v", err)
	}
	arr, ok := sliced.([]any)
	if !ok || len(arr) != 2 || arr[0].(map[string]any)["name"] != "B" || arr[1].(map[string]any)["name"] != "C" {
		t.Fatalf("unexpected slice result: %#v", sliced)
	}

	tail, err := Pointer(doc, "/data[-1:]")
	if err != nil || len(tail.([]any)) != 1 || tail.([]any)[0].(map[string]any)["name"] != "D" {
		t.Fatalf("unexpected negative slice: %#v err=%v", tail, err)
	}

	single, err := Pointer(doc, "/data/0/name")
	if err != nil || single != "A" {
		t.Fatalf("unexpected RFC 6901 lookup: %#v err=%v", single, err)
	}
}

func TestRiskClassificationExpandedReadAndSensitive(t *testing.T) {
	// Expanded READ_METHODS must classify as read (no plan bloat!).
	readMethods := []string{
		"frappe.desk.reportview.get",
		"frappe.desk.reportview.get_count",
		"frappe.www.printview.get_html_and_style",
		"frappe.desk.form.load.getdoc",
		"frappe.desk.form.load.getdoctype",
		"frappe.core.page.permission_manager.permission_manager.get_permissions",
		"erpnext.stock.get_item_details.get_item_details",
		"frappe.model.utils.user_settings.get",
	}
	for _, m := range readMethods {
		r := RiskOf(RequestSpec{Method: "POST", Path: "/api/method/" + m})
		if r.Level != "read" {
			t.Fatalf("expected %s to classify as read, got %+v", m, r)
		}
	}

	// Unknown GET RPC must remain sensitive.
	if r := RiskOf(RequestSpec{Method: "GET", Path: "/api/method/custom_app.wipe"}); r.Level != "sensitive" {
		t.Fatalf("expected unknown GET RPC to be sensitive, got %+v", r)
	}

	// Expanded SENSITIVE_DOCTYPES.
	for _, dt := range []string{"Role Profile", "Module Profile", "Print Format", "Report", "Workspace", "Workspace Sidebar", "Desktop Icon", "Scheduled Job Type"} {
		r := RiskOf(RequestSpec{Method: "PUT", Path: ResourcePath(dt, "X"), JSONBody: map[string]any{"title": "a"}})
		if r.Level != "sensitive" {
			t.Fatalf("expected sensitive DocType %q to classify as sensitive, got %+v", dt, r)
		}
	}

	// Custom DocType write classifies as write (no MCP allowlist!).
	if r := RiskOf(RequestSpec{Method: "POST", Path: "/api/resource/My%20Custom%20Doc", JSONBody: map[string]any{"title": "x"}}); r.Level != "write" {
		t.Fatalf("expected custom DocType write to classify as write, got %+v", r)
	}

	// Dispatch override is sensitive.
	qp := &QueryParams{Pairs: []QueryPair{{Key: "cmd", Value: "custom.delete"}}}
	if r := RiskOf(RequestSpec{Method: "GET", Path: "/api/resource/Task", Params: qp}); r.Level != "sensitive" {
		t.Fatalf("expected dispatch override to be sensitive, got %+v", r)
	}
}
