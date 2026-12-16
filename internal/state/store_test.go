package state

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/requests"
)

func testSettings(t *testing.T, extra map[string]string) config.Settings {
	t.Helper()
	dir := t.TempDir()
	m := map[string]string{
		"ERPNEXT_URL":                 "https://erpnext.example",
		"ERPNEXT_API_KEY":             "k",
		"ERPNEXT_API_SECRET":          "s",
		"ERPNEXT_STATE_DIR":           dir,
		"ERPNEXT_ALLOWED_LOCAL_ROOTS": dir,
		"ERPNEXT_INLINE_RESULT_BYTES": "1024",
	}
	for k, v := range extra {
		m[k] = v
	}
	s, err := config.LoadFromMap(m, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSQLiteWALIsolatedFilenameAndTTLGC(t *testing.T) {
	s := testSettings(t, nil)
	st, err := Open(s)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if !strings.HasSuffix(st.DBPath(), "state-"+s.IdentityShort()+".sqlite3") {
		t.Fatalf("expected isolated DB filename, got %s", st.DBPath())
	}

	var mode string
	if err := st.db.QueryRow("PRAGMA journal_mode;").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if strings.ToLower(mode) != "wal" {
		t.Fatalf("expected WAL journal_mode, got %q", mode)
	}

	// Store durable upload + durable plan + ephemeral read cache.
	durableBody := []byte(`{"durable":"upload"}`)
	up, err := st.Put(s, durableBody, "application/json")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := st.Prepare(s, map[string]any{"label": "durable plan", "steps": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	ephBody := []byte(strings.Repeat("E", 4096))
	eph, err := st.PutEphemeral(s, ephBody, "application/json")
	if err != nil {
		t.Fatal(err)
	}

	beforeBytes, err := st.TotalBytes()
	if err != nil || beforeBytes < 4096 {
		t.Fatalf("expected O(1) total_bytes >= 4096, got %d err=%v", beforeBytes, err)
	}

	// Expire only the ephemeral artifact and run GC.
	if err := st.BackdateArtifactForTest(eph["artifact_id"].(string), 1); err != nil {
		t.Fatal(err)
	}
	count, freed, err := st.GCExpired()
	if err != nil || count != 1 || freed != 4096 {
		t.Fatalf("expected GC to reclaim 1 artifact (4096 bytes), got count=%d freed=%d err=%v", count, freed, err)
	}
	afterBytes, _ := st.TotalBytes()
	if afterBytes != beforeBytes-4096 {
		t.Fatalf("O(1) counter drift: before=%d after=%d", beforeBytes, afterBytes)
	}
	// Ephemeral is gone, durable upload & plan remain intact!
	if _, _, err := st.Get(s, eph["artifact_id"].(string)); err == nil {
		t.Fatal("expired ephemeral artifact should have been removed")
	}
	if got, _, err := st.Get(s, up["artifact_id"].(string)); err != nil || string(got) != string(durableBody) {
		t.Fatalf("durable upload should survive GC: %v", err)
	}
	if _, err := st.Plan(s, plan.PlanID); err != nil {
		t.Fatalf("durable plan should survive GC: %v", err)
	}
}

func TestUTF8ReadRuneSafeSlicingAndLocalExport(t *testing.T) {
	s := testSettings(t, nil)
	st, err := Open(s)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Build JSON with multi-byte Chinese characters.
	src, _ := requests.Canonical(map[string]any{
		"data": []any{
			map[string]any{"name": "物料一", "desc": strings.Repeat("铸件", 200)},
			map[string]any{"name": "物料二", "desc": strings.Repeat("质检", 200)},
			map[string]any{"name": "物料三", "desc": strings.Repeat("订单", 200)},
		},
	})
	saved, err := st.PutEphemeral(s, src, "application/json")
	if err != nil {
		t.Fatal(err)
	}
	id := saved["artifact_id"].(string)

	// Reassemble via odd-sized UTF-8 chunks (every chunk must remain valid UTF-8!).
	var rebuilt strings.Builder
	offset := 0
	for {
		chunk, err := st.Read(s, id, ReadOptions{Offset: offset, Limit: 500})
		if err != nil {
			t.Fatal(err)
		}
		if chunk["encoding"] != "utf-8" {
			t.Fatalf("expected default utf-8 encoding, got %v", chunk["encoding"])
		}
		part := chunk["data"].(string)
		if !utf8.ValidString(part) {
			t.Fatalf("UTF-8 chunk split a multi-byte rune at offset %d", offset)
		}
		rebuilt.WriteString(part)
		if !chunk["has_more"].(bool) {
			break
		}
		offset = chunk["next_offset"].(int)
	}
	if rebuilt.String() != string(src) {
		t.Fatalf("rebuilt UTF-8 content mismatch: got len=%d want len=%d", rebuilt.Len(), len(src))
	}

	// JSON pointer array slice + export to local file inside allowed root.
	exportPath := filepath.Join(s.AllowedLocalRoots[0], "exported.json")
	exp, err := st.Read(s, id, ReadOptions{JSONPointer: "/data[1:3]", DestPath: exportPath})
	if err != nil {
		t.Fatalf("export failed: %v", err)
	}
	if exp["exported"] != true {
		t.Fatalf("expected exported=true, got %+v", exp)
	}
	diskBytes, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(diskBytes), "物料二") || !strings.Contains(string(diskBytes), "物料三") || strings.Contains(string(diskBytes), "物料一") {
		t.Fatalf("unexpected exported slice content: %s", string(diskBytes))
	}
}

func TestChunkedUploadLocalFileAndConcurrentClaim(t *testing.T) {
	s := testSettings(t, nil)
	st, err := Open(s)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Chunked upload completeness checks.
	payload := []byte(`{"rows":["中文","完整"]}`)
	up, err := st.BeginUpload(s, len(payload), requests.Digest(payload), "application/json")
	if err != nil {
		t.Fatal(err)
	}
	uid := up["artifact_id"].(string)
	if _, _, err := st.Get(s, uid); err == nil {
		t.Fatal("unfinalized artifact must not be readable")
	}
	if _, err := st.AppendUpload(s, uid, 1, base64.StdEncoding.EncodeToString(payload[:3])); err == nil {
		t.Fatal("out-of-order offset must be rejected")
	}
	if _, err := st.AppendUpload(s, uid, 0, base64.StdEncoding.EncodeToString(payload[:5])); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeUpload(s, uid); err == nil {
		t.Fatal("incomplete upload must fail finalize")
	}
	if _, err := st.AppendUpload(s, uid, 5, base64.StdEncoding.EncodeToString(payload[5:])); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinalizeUpload(s, uid); err != nil {
		t.Fatal(err)
	}
	got, _, err := st.Get(s, uid)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("unexpected finalized payload: %q err=%v", string(got), err)
	}

	// PutLocalFile inside allowed root.
	localFile := filepath.Join(s.AllowedLocalRoots[0], "client_script.js")
	scriptBody := "frappe.ui.form.on('Sales Order', { refresh(frm) {} });\n"
	if err := os.WriteFile(localFile, []byte(scriptBody), 0o600); err != nil {
		t.Fatal(err)
	}
	lf, err := st.PutLocalFile(s, localFile, "")
	if err != nil {
		t.Fatalf("PutLocalFile failed: %v", err)
	}
	if lf["sha256"] != requests.Digest([]byte(scriptBody)) {
		t.Fatalf("unexpected file sha256: %v", lf["sha256"])
	}

	// Concurrent Claim() anti-replay under -race.
	plan, err := st.Prepare(s, map[string]any{"label": "race", "steps": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	var wins int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.Claim(s, plan.PlanID, plan.RequestSHA256, "approved")
			if err == nil && ok {
				atomic.AddInt32(&wins, 1)
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("expected exactly 1 Claim() winner, got %d", wins)
	}

	// Verify expired plan cannot be claimed.
	plan2, err := st.Prepare(s, map[string]any{"label": "exp", "steps": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.ExpirePlanForTest(plan2.PlanID, float64(time.Now().Add(-time.Minute).Unix()))
	ok, err := st.Claim(s, plan2.PlanID, plan2.RequestSHA256, "approved")
	if err != nil || ok {
		t.Fatalf("expired plan must not be claimed: ok=%v err=%v", ok, err)
	}
}
