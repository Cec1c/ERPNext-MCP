package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/frappe"
	"github.com/Cec1c/ERPNext-MCP/internal/requests"
	"github.com/Cec1c/ERPNext-MCP/internal/schema"
	"github.com/Cec1c/ERPNext-MCP/internal/state"
)

type mockERP struct {
	mu           sync.Mutex
	docs         map[string]map[string]any
	getDocCalls  int32
	putCalls     int32
	methodCalls  int32
	failPath     string
	hangPath     string
	tamperScript bool
}

func newMockERP(t *testing.T) (*mockERP, *httptest.Server) {
	t.Helper()
	m := &mockERP{
		docs: map[string]map[string]any{
			"Task/T1": {
				"doctype":   "Task",
				"name":      "T1",
				"docstatus": 0,
				"modified":  "2026-12-16 01:00:00",
				"subject":   "Old Subject",
				"items": []any{
					map[string]any{"name": "row-1", "item_code": "ITEM-A", "qty": float64(2)},
					map[string]any{"name": "row-2", "item_code": "ITEM-B", "qty": float64(5)},
				},
			},
			"Task/T2": {
				"doctype":   "Task",
				"name":      "T2",
				"docstatus": 0,
				"modified":  "2026-12-16 01:00:00",
				"subject":   "Second Task",
			},
			"Client Script/CS-1": {
				"doctype":   "Client Script",
				"name":      "CS-1",
				"docstatus": 0,
				"modified":  "2026-12-16 01:00:00",
				"script":    "old",
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		m.mu.Lock()
		failPath := m.failPath
		hangPath := m.hangPath
		tamper := m.tamperScript
		m.mu.Unlock()

		if hangPath != "" && r.URL.Path == hangPath {
			time.Sleep(350 * time.Millisecond)
			return
		}
		if failPath != "" && r.URL.Path == failPath && r.Method != "GET" {
			w.WriteHeader(http.StatusExpectationFailed)
			_ = json.NewEncoder(w).Encode(map[string]any{"exc_type": "ValidationError", "exception": "failed step"})
			return
		}

		if r.URL.Path == "/api/desk/form/load/getdoctype" || r.URL.Path == "/api/method/frappe.desk.form.load.getdoctype" {
			dt := r.URL.Query().Get("doctype")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"docs": []any{
					map[string]any{
						"name": dt,
						"fields": []any{
							map[string]any{"fieldname": "subject", "label": "Subject", "fieldtype": "Data"},
							map[string]any{"fieldname": "script", "label": "Script", "fieldtype": "Code"},
							map[string]any{"fieldname": "items", "label": "Items", "fieldtype": "Table", "options": "Task Item"},
						},
					},
				},
			})
			return
		}
		if r.URL.Path == "/api/method/frappe.auth.get_logged_user" {
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Administrator"})
			return
		}
		if r.URL.Path == "/api/method/frappe.client.get_value" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			dt, _ := body["doctype"].(string)
			filters, _ := body["filters"].(map[string]any)
			name, _ := filters["name"].(string)
			m.mu.Lock()
			_, ok := m.docs[dt+"/"+name]
			m.mu.Unlock()
			if ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"name": name}})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{"message": nil})
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/method/") {
			atomic.AddInt32(&m.methodCalls, 1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"accepted": true, "echo": body}})
			return
		}

		dt, name := requests.DocumentTarget(r.URL.Path)
		if dt != "" && name != "" {
			key := dt + "/" + name
			switch r.Method {
			case "GET":
				atomic.AddInt32(&m.getDocCalls, 1)
				m.mu.Lock()
				doc, ok := m.docs[key]
				var cp map[string]any
				if ok {
					cp = deepCloneMap(doc)
				}
				m.mu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					_ = json.NewEncoder(w).Encode(map[string]any{"exc_type": "DoesNotExistError"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": cp})
				return
			case "PUT":
				atomic.AddInt32(&m.putCalls, 1)
				var patch map[string]any
				_ = json.NewDecoder(r.Body).Decode(&patch)
				m.mu.Lock()
				cur, ok := m.docs[key]
				if !ok {
					m.mu.Unlock()
					w.WriteHeader(http.StatusNotFound)
					return
				}
				// Enforce Frappe native modified optimistic lock!
				if pm, has := patch["modified"].(string); has && pm != "" && pm != cur["modified"] {
					m.mu.Unlock()
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]any{"exc_type": "TimestampMismatchError", "exception": "Document modified"})
					return
				}
				for k, v := range patch {
					cur[k] = v
				}
				if tamper {
					if s, ok := cur["script"].(string); ok {
						cur["script"] = s + "\n// tampered"
					}
				}
				cur["modified"] = "2026-12-16 02:00:00"
				cp := deepCloneMap(cur)
				m.mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"data": cp})
				return
			case "DELETE":
				m.mu.Lock()
				delete(m.docs, key)
				m.mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "ok"})
				return
			}
		}
		if dt != "" && r.Method == "POST" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			body["doctype"] = dt
			body["name"] = "NEW-1"
			body["docstatus"] = 0
			body["modified"] = "2026-12-16 02:00:00"
			m.mu.Lock()
			m.docs[dt+"/NEW-1"] = deepCloneMap(body)
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"data": body})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"message": "ok"})
	}))
	return m, srv
}

func makeEngine(t *testing.T, url string, safeMode string, timeoutSec string, stateDir string) (*Engine, *state.Store, *frappe.Client, config.Settings) {
	t.Helper()
	if stateDir == "" {
		stateDir = t.TempDir()
	}
	if timeoutSec == "" {
		timeoutSec = "5"
	}
	settings, err := config.LoadFromMap(map[string]string{
		"ERPNEXT_URL":                 url,
		"ERPNEXT_API_KEY":             "k",
		"ERPNEXT_API_SECRET":          "s",
		"ERPNEXT_ENV_LABEL":           "staging",
		"safe_mode":                   safeMode,
		"ERPNEXT_STATE_DIR":           stateDir,
		"ERPNEXT_ALLOWED_LOCAL_ROOTS": stateDir,
		"ERPNEXT_TIMEOUT":             timeoutSec,
	}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(settings)
	if err != nil {
		t.Fatal(err)
	}
	cl := frappe.NewClient(settings)
	eng := New(settings, cl, st, schema.NewCache())
	return eng, st, cl, settings
}

func TestSafeModeTiersFieldDiffAndNoRedundantGetDoc(t *testing.T) {
	m, srv := newMockERP(t)
	defer srv.Close()

	// safe_mode=1: ordinary draft update does 1 read (preflight) + 1 PUT + 1 readback = 2 get_doc total!
	eng1, st1, cl1, _ := makeEngine(t, srv.URL, "1", "5", "")
	defer st1.Close()
	defer cl1.Close()

	ctx := context.Background()
	res, err := eng1.UpdateDoc(ctx, UpdateDocOptions{
		DocType: "Task",
		Name:    "T1",
		Fields:  map[string]any{"subject": "Updated Subject"},
	})
	if err != nil {
		t.Fatalf("safe_mode=1 draft UpdateDoc failed: %v", err)
	}
	if res["status"] != "completed" || res["env_label"] != "staging" || res["target"] != srv.URL {
		t.Fatalf("unexpected completed receipt: %+v", res)
	}
	if got := atomic.LoadInt32(&m.getDocCalls); got != 2 {
		t.Fatalf("expected exactly 2 get_doc calls (1 preflight + 1 readback, NOT 4!), got %d", got)
	}

	// safe_mode=2: even ordinary draft update MUST require plan confirmation + include field_diff!
	eng2, st2, cl2, _ := makeEngine(t, srv.URL, "2", "5", "")
	defer st2.Close()
	defer cl2.Close()

	plan, err := eng2.UpdateDoc(ctx, UpdateDocOptions{
		DocType: "Task",
		Name:    "T1",
		Fields:  map[string]any{"subject": "Strict Mode Subject"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan["confirmation_required"] != true || plan["status"] != "prepared" {
		t.Fatalf("safe_mode=2 must require confirmation on ordinary write: %+v", plan)
	}
	step0 := plan["steps"].([]map[string]any)[0]
	fd := step0["field_diff"].(map[string]any)
	subDiff := fd["subject"].(map[string]any)
	if subDiff["old"] != "Updated Subject" || subDiff["new"] != "Strict Mode Subject" {
		t.Fatalf("expected old->new field_diff, got %+v", fd)
	}

	// Lowering safe_mode to 0 MUST NOT silently downgrade an already prepared plan!
	eng0SameDB, st0, cl0, _ := makeEngine(t, srv.URL, "0", "5", eng2.settings.StateDir)
	defer st0.Close()
	defer cl0.Close()
	noConf, err := eng0SameDB.Execute(ctx, plan["plan_id"].(string), plan["request_sha256"].(string), "")
	if err != nil {
		t.Fatal(err)
	}
	if noConf["confirmation_required"] != true || noConf["status"] != "prepared" {
		t.Fatalf("lowering safe_mode must never bypass confirmation on an existing plan: %+v", noConf)
	}
}

func TestSafeModeZeroStillAppliesOptimisticLockUnlessForce(t *testing.T) {
	m, srv := newMockERP(t)
	defer srv.Close()
	eng0, st0, cl0, _ := makeEngine(t, srv.URL, "0", "5", "")
	defer st0.Close()
	defer cl0.Close()

	ctx := context.Background()
	// With stale expected_modified under safe_mode=0, update MUST be rejected!
	if _, err := eng0.UpdateDoc(ctx, UpdateDocOptions{
		DocType:          "Task",
		Name:             "T1",
		Fields:           map[string]any{"subject": "Stale"},
		ExpectedModified: "1999-01-01 00:00:00",
	}); err == nil {
		t.Fatal("expected stale expected_modified to fail even under safe_mode=0")
	}

	// With default force=false under safe_mode=0, UpdateDoc reads modified (optimistic lock).
	beforeGets := atomic.LoadInt32(&m.getDocCalls)
	res, err := eng0.UpdateDoc(ctx, UpdateDocOptions{
		DocType: "Task",
		Name:    "T1",
		Fields:  map[string]any{"subject": "Locked Update"},
	})
	if err != nil || res["status"] != "completed" {
		t.Fatalf("expected locked update under safe_mode=0 to succeed: %+v err=%v", res, err)
	}
	if atomic.LoadInt32(&m.getDocCalls) <= beforeGets {
		t.Fatal("expected safe_mode=0 with force=false to fetch modified for optimistic lock")
	}
}

func TestChildOpsAndFieldArtifactSHA256Readback(t *testing.T) {
	m, srv := newMockERP(t)
	defer srv.Close()

	dir := t.TempDir()
	eng, st, cl, settings := makeEngine(t, srv.URL, "1", "5", dir)
	defer st.Close()
	defer cl.Close()
	ctx := context.Background()

	// 1. child_ops: append + update_by_name + delete_by_name safely preserves untouched rows & computes summary!
	plan, err := eng.UpdateDoc(ctx, UpdateDocOptions{
		DocType: "Task",
		Name:    "T1",
		ChildOps: []ChildOp{
			{Table: "items", Op: "update_by_name", Name: "row-1", Row: map[string]any{"qty": float64(10)}},
			{Table: "items", Op: "delete_by_name", Name: "row-2"},
			{Table: "items", Op: "append", Row: map[string]any{"item_code": "ITEM-C", "qty": float64(7)}},
		},
	})
	if err != nil {
		t.Fatalf("child_ops UpdateDoc failed: %v", err)
	}
	// Child table changes are sensitive under safe_mode=1.
	if plan["confirmation_required"] != true {
		t.Fatalf("expected confirmation_required=true for child_ops under safe_mode=1, got %+v", plan)
	}
	step0 := plan["steps"].([]map[string]any)[0]
	cc := step0["child_table_changes"].(map[string]any)["items"].(map[string]any)
	if cc["before"] != float64(2) || cc["after"] != float64(2) || cc["added"] != float64(1) || cc["updated"] != float64(1) || cc["removed"] != float64(1) {
		t.Fatalf("unexpected child_table_changes summary: %+v", cc)
	}

	execRes, err := eng.Execute(ctx, plan["plan_id"].(string), plan["request_sha256"].(string), "Approved child ops")
	if err != nil || execRes["status"] != "completed" {
		t.Fatalf("child_ops Execute failed: %+v err=%v", execRes, err)
	}
	items := m.docs["Task/T1"]["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["qty"] != float64(10) || items[1].(map[string]any)["item_code"] != "ITEM-C" {
		t.Fatalf("unexpected persisted child rows: %#v", items)
	}

	// 2. field_artifacts: bind local file into Client Script.script and verify exact SHA-256 on readback!
	scriptPath := filepath.Join(dir, "my_script.js")
	scriptText := "frappe.ui.form.on('Task', { refresh() { console.log('你好'); } });\n"
	if err := os.WriteFile(scriptPath, []byte(scriptText), 0o600); err != nil {
		t.Fatal(err)
	}
	art, err := st.PutLocalFile(settings, scriptPath, "")
	if err != nil {
		t.Fatal(err)
	}
	planCS, err := eng.UpdateDoc(ctx, UpdateDocOptions{
		DocType:        "Client Script",
		Name:           "CS-1",
		FieldArtifacts: map[string]string{"script": art["artifact_id"].(string)},
	})
	if err != nil {
		t.Fatal(err)
	}
	execCS, err := eng.Execute(ctx, planCS["plan_id"].(string), planCS["request_sha256"].(string), "Approve script deploy")
	if err != nil || execCS["status"] != "completed" {
		t.Fatalf("script deploy failed: %+v err=%v", execCS, err)
	}
	rb := execCS["steps"].([]map[string]any)[0]["readback"].(map[string]any)
	if rb["fields_verified"] != true || rb["verified"] != true {
		t.Fatalf("expected SHA-256 fields_verified=true on readback, got %+v", rb)
	}

	// Verify tamper detection fails fields_verified!
	m.mu.Lock()
	m.tamperScript = true
	m.mu.Unlock()
	eng0, st0, cl0, _ := makeEngine(t, srv.URL, "0", "5", dir)
	defer st0.Close()
	defer cl0.Close()
	resTamper, err := eng0.UpdateDoc(ctx, UpdateDocOptions{
		DocType:        "Client Script",
		Name:           "CS-1",
		FieldArtifacts: map[string]string{"script": art["artifact_id"].(string)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rbT := resTamper["steps"].([]map[string]any)[0]["readback"].(map[string]any)
	if rbT["fields_verified"] != false || rbT["verified"] != false {
		t.Fatalf("expected tampered readback to flag fields_verified=false, got %+v", rbT)
	}
}

func TestUnknownNeverRetriedStaleConflictAndBatchContinueOnError(t *testing.T) {
	m, srv := newMockERP(t)
	defer srv.Close()

	// 1. Timeout produces 'unknown' and replay NEVER re-executes!
	engShort, stS, clS, _ := makeEngine(t, srv.URL, "1", "0.1", "")
	defer stS.Close()
	defer clS.Close()
	m.mu.Lock()
	m.hangPath = "/api/method/slow.op"
	m.mu.Unlock()

	ctx := context.Background()
	p, err := engShort.Prepare(ctx, []requests.RequestSpec{{Method: "POST", Path: "/api/method/slow.op"}}, PrepareOptions{ExpectedCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	res1, err := engShort.Execute(ctx, p["plan_id"].(string), p["request_sha256"].(string), "approve slow")
	if err != nil || res1["status"] != "unknown" {
		t.Fatalf("expected status=unknown on timeout, got %+v err=%v", res1, err)
	}
	// Replay must NOT re-execute!
	callsBefore := atomic.LoadInt32(&m.methodCalls)
	res2, err := engShort.Execute(ctx, p["plan_id"].(string), p["request_sha256"].(string), "approve slow")
	if err != nil || res2["replayed"] != true || res2["status"] != "unknown" {
		t.Fatalf("expected replayed unknown without re-execution, got %+v err=%v", res2, err)
	}
	if atomic.LoadInt32(&m.methodCalls) != callsBefore {
		t.Fatal("unknown plan must NEVER be re-executed")
	}

	// 2. Stale modified precondition blocks execution with conflict.
	eng, st, cl, _ := makeEngine(t, srv.URL, "1", "5", "")
	defer st.Close()
	defer cl.Close()
	delPlan, err := eng.Request(ctx, requests.RequestSpec{Method: "DELETE", Path: "/api/resource/Task/T1"}, RequestOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.docs["Task/T1"]["modified"] = "2026-12-16 09:99:99"
	m.mu.Unlock()
	conflictRes, err := eng.Execute(ctx, delPlan["plan_id"].(string), delPlan["request_sha256"].(string), "delete T1")
	if err != nil || conflictRes["status"] != "conflict" {
		t.Fatalf("expected conflict status on stale modified, got %+v err=%v", conflictRes, err)
	}

	// 3. BatchUpdateDocs with concurrency=2 and continue_on_error=true!
	m.mu.Lock()
	m.failPath = "/api/resource/Task/T1"
	m.mu.Unlock()
	engBatch, stB, clB, _ := makeEngine(t, srv.URL, "0", "5", "")
	defer stB.Close()
	defer clB.Close()
	batchRes, err := engBatch.BatchUpdateDocs(ctx, BatchUpdateOptions{
		Concurrency:     2,
		ContinueOnError: true,
		Updates: []BatchUpdateItem{
			{DocType: "Task", Name: "T1", Fields: map[string]any{"subject": "Fail Me"}},
			{DocType: "Task", Name: "T2", Fields: map[string]any{"subject": "Succeed Me"}},
		},
	})
	if err != nil {
		t.Fatalf("BatchUpdateDocs failed: %v", err)
	}
	if batchRes["status"] != "partial_failure" || batchRes["completed_count"] != 1 || batchRes["failed_count"] != 1 {
		t.Fatalf("expected partial_failure with 1 completed and 1 failed, got %+v", batchRes)
	}
	if m.docs["Task/T2"]["subject"] != "Succeed Me" {
		t.Fatalf("expected T2 to have been updated despite T1 failure")
	}
}
