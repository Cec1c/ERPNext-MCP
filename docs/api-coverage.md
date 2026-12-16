# HTTP API Coverage Contract

ERPNext-MCP `1.0.0` is an authenticated HTTP API bridge for Frappe / ERPNext. It does not deploy a custom Frappe app, execute arbitrary Python/SQL, or bypass Frappe permissions or `@frappe.whitelist()` checks.

| API Behavior | MCP Route / Tool | Verification |
| --- | --- | --- |
| v1 resource CRUD, filters, `or_filters`, ordering, pagination | `erpnext_doc_*` / `erpnext_api_request` | Contract tests; live read-only Frappe 16 smoke |
| Child-table queries (`parent=`), `group_by` (incl. Frappe 16 dict aggregates), `count_only` | `erpnext_doc_list` (auto-routes to `frappe.client.get_list` / `get_count`) | Unit tests; live Frappe 16 read smoke |
| Non-admin merged schema (`Custom Field` + `Property Setter` + user perms) | `erpnext_doctype_schema` (`frappe.desk.form.load.getdoctype`, fallback `/api/v2/doctype/{dt}/meta`) | Non-admin 403-mocked system-table tests; live Frappe 16 smoke |
| Bilingual accessible DocType resolution | `erpnext_resolve_doctype` (`frappe.desk.search.search_link` + workspace/glossary enrichment) | Unit tests; live Frappe 16 smoke (`"质检"`) |
| v2 document CRUD, metadata, count, copy | `erpnext_api_request` (`/api/v2/document/...`, `/api/v2/doctype/...`) | Contract tests; live Frappe 16 v2 smoke |
| Arbitrary whitelisted RPC (`GET`/`POST`/`PUT`/`PATCH`/`DELETE`, v1/v2) | `erpnext_call_method` / `erpnext_api_request` | Expanded `READ_METHODS` & unknown-RPC confirmation tests |
| Submit / cancel / row-level child patch / batch updates | `erpnext_doc_submit`, `erpnext_doc_cancel`, `erpnext_doc_update` (`child_ops`), `erpnext_doc_batch_update` | Frozen-plan, `field_diff`, optimistic lock, and `continue_on_error` tests |
| Query Reports with row slicing | `erpnext_report_run` (`max_rows`, `offset`, `columns_only`) | Pagination & full artifact retention tests |
| Local file injection & SHA-256 readback | `erpnext_input_from_file` + `field_artifacts` | Local-root jail + SHA-256 match/tamper tests |
| Multipart upload, URL-encoded form, raw base64, explicit JSON `null`, repeated query params | `erpnext_api_request` | Transport parity tests |
| Complete response artifacts, UTF-8 rune-safe reading, JSON pointer slicing, local export | `erpnext_result_read` (`/data[0:50]`, `dest_path`) | Multi-byte UTF-8, slice, and export tests |
| Token / OAuth Bearer auth & HTTP pass-through | Env config or Streamable HTTP `Authorization` header | Identity-isolation & Streamable HTTP E2E tests |

## Error Handling & Boundaries

- **Unified error decoding:** Both read (`Client.Request`) and write (`Client.Send`) paths decode Frappe's nested `_server_messages` into inline `error_summary`, `exception_type`, `errors`, and `warnings`—even when raw response bodies exceed `ERPNEXT_INLINE_RESULT_BYTES`.
- **403 semantic triage:** HTTP 403 responses include structured `error_kind` (`doctype_not_found_or_misspelled`, `field_not_permitted`, `child_table_requires_parent`, `permission_denied`) and an actionable `hint`.
- **Redirect & cookie hygiene:** Redirects (`3xx`) are returned raw and never followed with ERPNext credentials. `Set-Cookie` headers are stripped from tool outputs.
- **Preflight vs posting:** `dry_run=true` validates structure, schema/links, and field diffs; it does not simulate Frappe controller hooks, stock/GL posting, or background jobs.
- **No cross-request atomicity:** Multi-step batches are not atomic; failed steps never trigger speculative client-side rollbacks. `unknown` transport outcomes are recorded and never auto-retried.
- **Confirmation model:** Safe Mode confirmation records agent-attested user approval bound to an immutable plan hash (`request_sha256`).
