# Usage and Operations

ERPNext-MCP `1.0.0` bridges AI agents to Frappe / ERPNext HTTP APIs (v1 and v2) with non-admin metadata discovery, unified error decoding, row-level child-table patching, SHA-256 content verification, and SQLite WAL immutable plans.

## Discovery & Non-Admin Queries

### Resolve Chinese or English DocTypes

Non-System-Manager accounts cannot read system `DocType` or `Custom Field` tables directly. Use `erpnext_resolve_doctype` and `erpnext_doctype_schema` instead:

```json
{
  "tool": "erpnext_resolve_doctype",
  "arguments": {"query": "质检", "limit": 8}
}
```

`erpnext_resolve_doctype` searches accessible DocTypes via Frappe's permission-aware `frappe.desk.search.search_link` (preserving live translated labels) and returns `{doctype, label_zh, module, is_table, permissions}`.

### Inspect Deduplicated Bilingual Schema

```json
{
  "tool": "erpnext_doctype_schema",
  "arguments": {"doctype": "Sales Order", "query": "客户"}
}
```

Backed by Frappe's native `frappe.desk.form.load.getdoctype`, this automatically reflects `Custom Field` and `Property Setter` overrides, returns effective user `permissions` plus per-field `can_read` / `can_write` (honoring `permlevel`), strips layout breaks, and keeps `link_fields` / `select_fields` / `table_fields` as compact fieldname lists.

### Child Tables, Grouping, and Single-Call Counts

`erpnext_doc_list` supports child tables (`parent=`), aggregations (`group_by=`), and `count_only=true`:

```json
{
  "tool": "erpnext_doc_list",
  "arguments": {
    "doctype": "Sales Order Item",
    "parent": "Sales Order",
    "fields": ["name", "parent", "item_code", "qty"],
    "limit": 20
  }
}
```

For Frappe 16 `group_by` aggregations, pass dict aggregate objects inside `fields`:

```json
{
  "tool": "erpnext_doc_list",
  "arguments": {
    "doctype": "Sales Order",
    "fields": ["status", {"COUNT": "name", "as": "total"}],
    "group_by": "status"
  }
}
```

Use `count_only: true` to fetch an exact `total_count` in one HTTP call.

### Document Projection & Paginated Reports

- `erpnext_doc_get`: pass `fields: ["customer", "status"]` and/or `child_tables: ["items"]` to project only needed fields from large documents.
- `erpnext_report_run`: defaults to `max_rows=50`, `offset=0` (or `columns_only=true`), automatically saving the complete report to an ephemeral artifact (`full_result_id`) whenever rows are sliced.

## Safe Mutations

### Row-Level Child Table Patching (`child_ops`)

Avoid full child-table replacement when adding, editing, or removing individual rows. `erpnext_doc_update` reads the current document once, pins its `modified` timestamp for optimistic locking (even under `safe_mode=0`, unless `force=true`), applies `child_ops` safely without dropping untouched rows, and computes `field_diff` + `child_table_changes`:

```json
{
  "tool": "erpnext_doc_update",
  "arguments": {
    "doctype": "Role Profile",
    "name": "QA Supervisor",
    "child_ops": [
      {"table": "roles", "op": "append", "row": {"role": "Quality Manager"}},
      {"table": "roles", "op": "update_by_name", "name": "row-id-1", "row": {"role": "Stock User"}},
      {"table": "roles", "op": "delete_by_name", "name": "row-id-2"}
    ],
    "dry_run": true
  }
}
```

### Local File Injection & SHA-256 Readback (`field_artifacts`)

For long `Client Script`, `Server Script`, `Print Format` HTML/CSS, or JSON payloads, avoid escaping code inside JSON tool arguments:

1. Call `erpnext_input_from_file(path="scripts/order_check.py")` (must reside inside `ERPNEXT_ALLOWED_LOCAL_ROOTS`). This computes byte length and SHA-256 and returns `artifact_id`.
2. Pass `field_artifacts: {"script": "<artifact_id>"}` to `erpnext_doc_create` or `erpnext_doc_update`.
3. Post-write `_readback` verifies exact SHA-256 equality on the saved field (`fields_verified: true`).

### Batch Document Updates

`erpnext_doc_batch_update` pre-fetches current `modified` timestamps with bounded concurrency (`concurrency: 1..4`), URL-encodes paths automatically, supports per-item `child_ops` / `field_artifacts`, and freezes all updates into one confirmable plan. Set `continue_on_error: true` to keep running remaining documents on upstream validation errors (default `false` stops at the first error). Batches are **not atomic**.

### Safe Mode (0 / 1 / 2) & Frozen Plan Execution

- `safe_mode=0` (default): direct execution (optimistic `modified` lock still active unless `force=true`).
- `safe_mode=1`: plan confirmation required for `DELETE`, `submit`, `cancel`, sensitive DocTypes (`User`, `Role`, `Role Profile`, `Module Profile`, `Custom DocPerm`, `Server Script`, `Client Script`, `Print Format`, `Report`, `Workspace`, `GL Entry`, `Stock Ledger Entry`, etc.), child-table modifications, mutating batches, and unknown RPCs.
- `safe_mode=2`: plan confirmation required for **all** writes.

Pass `plan_id`, `request_sha256`, and actual in-scope user approval text to `erpnext_plan_execute`. A plan prepared under a stricter `safe_mode` cannot be silently downgraded by lowering `safe_mode` later.

## Large Results, Slicing & Local Export

Responses larger than `ERPNEXT_INLINE_RESULT_BYTES` (default `32768`) are saved in full as ephemeral artifacts while preserving key fields (`ok`, `status`, `error_summary`, `errors`, `warnings`, `error_kind`, `hint`, `plan_id`, `target`, `env_label`) inline.

Read them with `erpnext_result_read`:

- Default `encoding="utf-8"` for JSON/text (rune-safe chunk boundaries so multi-byte Chinese characters are never split), `limit` up to `32768` bytes, or `encoding="base64"` for binary files/PDFs.
- RFC 6901 `json_pointer` with array slicing: e.g. `"/data[0:50]"`, `"/result[-10:]"`, `"/docs/0/fields[0:20]"`.
- Export directly to a local file inside `ERPNEXT_ALLOWED_LOCAL_ROOTS` via `dest_path` (ideal for large read-only audits or downloading attachments/PDFs).

## State Storage, TTL GC & Recovery

- Each credential identity writes to its own `ERPNEXT_STATE_DIR/state-<identity8>.sqlite3` file in SQLite **WAL** mode (`busy_timeout=5000`, `synchronous=NORMAL`) with O(1) incremental byte tracking.
- Ephemeral read-response artifacts are automatically garbage-collected after `ERPNEXT_ARTIFACT_TTL_HOURS` (default `24`). Durable plans, execution events, and input uploads are preserved.
- Network timeouts or interrupted writes record `status="unknown"` and are **never auto-retried**. Inspect receipts (`erpnext_plan_list` in `full` profile) and ERPNext state before taking further action.
- Use `erpnext_health_check(include_error_log_baseline=true)` before and after changes (or `erpnext-mcp smoke`) to verify `Error Log` delta is `+0`.

## Container Usage

```bash
docker build -t erpnext-mcp:1.0.0 .
docker run --rm -i --env-file .env -e ERPNEXT_STATE_DIR=/state -v erpnext-mcp-state:/state erpnext-mcp:1.0.0
```
