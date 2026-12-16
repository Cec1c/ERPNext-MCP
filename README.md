<div align="center">

# ERPNext MCP

[![Go 1.26](https://img.shields.io/static/v1?label=Go&message=1.26&color=00ADD8&style=flat-square&logo=go&logoColor=white)](https://go.dev/)
[![Official MCP Go SDK](https://img.shields.io/static/v1?label=MCP%20SDK&message=Go%20Official&color=2563EB&style=flat-square)](https://github.com/modelcontextprotocol/go-sdk)
[![SQLite WAL CGO=0](https://img.shields.io/static/v1?label=State&message=SQLite%20WAL%20%28CGO%3D0%29&color=003B57&style=flat-square&logo=sqlite&logoColor=white)](https://pkg.go.dev/modernc.org/sqlite)
[![Frappe API v1 and v2](https://img.shields.io/static/v1?label=Frappe%20API&message=v1%20%2F%20v2&color=0089FF&style=flat-square)](docs/api-coverage.md)
[![Transport stdio and Streamable HTTP](https://img.shields.io/static/v1?label=Transport&message=stdio%20%2F%20Streamable%20HTTP&color=10B981&style=flat-square)](#quick-start)
[![Stars](https://img.shields.io/github/stars/Cec1c/ERPNext-MCP?style=flat-square&label=stars)](https://github.com/Cec1c/ERPNext-MCP/stargazers)

A single-binary Go MCP server for ERPNext / Frappe AI agents, combining native v1/v2 HTTP API access, non-admin bilingual metadata discovery, row-level child-table patching, and SQLite WAL immutable plans.

[简体中文](README.zh-CN.md) ｜ [Quick Start](#quick-start) ｜ [Tools & Profiles](#tools--profiles) ｜ [Client Setup](docs/client-setup.md) ｜ [Usage Guide](docs/usage.md)

</div>

> [!NOTE]
> Version `1.0.0` is a pure-Go (`CGO_ENABLED=0`) rewrite built on the official MCP Go SDK and `modernc.org/sqlite`, eliminating Python virtual environment startup overhead and Windows `uv` executable lock errors. The archived Python 0.2 implementation remains available on tag [`v0.2.1-python`](https://github.com/Cec1c/ERPNext-MCP/tree/v0.2.1-python) and branch `legacy/python-0.2`.

## What It Does

- **Native Frappe REST v1/v2 and RPC without an MCP allowlist.** Call standard or custom DocTypes, child tables, Query Reports, file uploads/downloads, and custom `@frappe.whitelist()` methods directly. ERPNext's own permission model and server-side method whitelisting remain authoritative.
- **Non-System-Manager metadata and bilingual resolution.** `erpnext_doctype_schema` loads merged DocType metadata (including `Custom Field` and `Property Setter`) through Frappe's native `frappe.desk.form.load.getdoctype`, returning effective user permissions, per-field `can_read` / `can_write`, and Chinese/English labels without requiring access to system `DocType` or `Custom Field` tables. `erpnext_resolve_doctype` fuzzy-matches Chinese or English terms against accessible DocTypes.
- **Actionable 403 triage and unified error decoding.** Both read and write errors unwrap Frappe's nested `_server_messages` inline—even when the raw response exceeds the 32 KB inline budget. HTTP 403 errors are classified into `doctype_not_found_or_misspelled`, `field_not_permitted`, `child_table_requires_parent`, or `permission_denied` with concrete recovery hints.
- **Safe row-level writes, field diffs, and SHA-256 verification.** `erpnext_doc_update` supports row-level `child_ops` (`append`, `update_by_name`, `delete_by_name`) so adding or editing one row never risks silently deleting untouched child rows. Local scripts or HTML templates can be loaded via `erpnext_input_from_file`, bound into fields with `field_artifacts`, and verified byte-for-byte via SHA-256 on post-write readback.
- **Isolated SQLite WAL state with automatic TTL cleanup.** Each target credential identity uses its own `state-<hash8>.sqlite3` database with WAL mode, O(1) incremental byte tracking, and automatic TTL garbage collection (default 24h) for ephemeral read caches while preserving durable plans, execution receipts, and uploads.

## Quick Start

Requires **Go 1.26+** when building from source (no C compiler needed; `CGO_ENABLED=0`).

```powershell
git clone https://github.com/Cec1c/ERPNext-MCP.git
cd ERPNext-MCP
$env:CGO_ENABLED = "0"
go build -trimpath -ldflags="-s -w" -o erpnext-mcp.exe ./cmd/erpnext-mcp
```

On Linux/macOS:

```bash
git clone https://github.com/Cec1c/ERPNext-MCP.git
cd ERPNext-MCP
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o erpnext-mcp ./cmd/erpnext-mcp
```

### 1. Generate `.env` and `mcp.json`

Run the built-in setup wizard (interactive or flag-driven) to write a `0600` `.env` file, print a ready-to-paste `mcp.json` snippet, and optionally run a read-only connectivity check:

```powershell
.\erpnext-mcp.exe setup --url https://your-erpnext.example.com --api-key YOUR_KEY --api-secret YOUR_SECRET --env-label test --safe-mode 0 --test
```

Or copy [`.env.example`](.env.example) to `.env` manually. OAuth bearer tokens are supported via `ERPNEXT_ACCESS_TOKEN` (takes precedence over API key/secret).

### 2. Run over stdio (default) or Streamable HTTP

```powershell
# Default stdio transport (for Claude Desktop, Codex, Cursor, Windsurf, etc.)
.\erpnext-mcp.exe

# Streamable HTTP transport (loopback default; supports per-request Authorization pass-through)
.\erpnext-mcp.exe serve --transport http --listen 127.0.0.1:8080

# Strictly read-only live health & Error Log +0 smoke test
$env:ERPNEXT_ENV_FILE = "C:\path\to\.env.test"
.\erpnext-mcp.exe smoke --expect-url https://your-erpnext.example.com
```

Configure your MCP client using [mcp.json](mcp.json) with absolute paths and an explicit `ERPNEXT_ENV_FILE` per site. Calling `erpnext_config_status` confirms version `1.0.0`, `safe_mode`, `tool_profile`, target URL, and isolated `state_db` without contacting ERPNext.

## Safe Mode

Safe Mode controls whether mutations execute directly or pause behind an immutable SHA-256 plan (`plan_id` + `request_sha256` + atomic `claim()`).

| Operation | `safe_mode=0` (default) | `safe_mode=1` | `safe_mode=2` |
| --- | --- | --- | --- |
| Known read (`doc_list`, `doc_get`, `schema`, read RPCs) | Direct (bypasses `plans`) | Direct (bypasses `plans`) | Direct (bypasses `plans`) |
| Ordinary draft create / update | Direct (with optimistic `modified` lock) | Preflight + direct | Prepare → confirm once → execute |
| Delete, submit/cancel, sensitive DocType, child-table change, mutating batch, unknown RPC | Direct (still persists receipt) | Prepare → confirm once → execute | Prepare → confirm once → execute |
| Input checks (`expected_lengths`, SHA-256), `field_diff`, readback | Enabled | Enabled | Enabled |

> [!IMPORTANT]
> `safe_mode=0` is the default for low-friction development and testing, and `erpnext_doc_update` still pins Frappe's `modified` timestamp for optimistic locking unless `force=true` is explicitly passed. For production instances, set `safe_mode=1` (or `2`) and `ERPNEXT_ENV_LABEL=prod` so every receipt carries a clear target watermark. `dry_run=true` is a structural/link preflight and field-diff preview—never a server-side ledger or hook simulation.

When confirmation is required:

1. Call the write tool (or pass `dry_run=true`) to receive `plan_id`, `request_sha256`, `target`, `env_label`, `field_diff`, and `child_table_changes`.
2. Review the frozen scope with the user once for that plan or batch.
3. Call `erpnext_plan_execute(plan_id, request_sha256, user_confirmation)` using the actual approval text.
4. Plans cannot be downgraded after preparation, cannot cross credential identities, and an `unknown` transport outcome is never automatically retried.

> [!TIP]
> For non-System-Manager accounts, prefer `erpnext_resolve_doctype` and `erpnext_doctype_schema` over raw queries against `DocType` or `Custom Field`, and pass `parent="<ParentDocType>"` to `erpnext_doc_list` when reading child tables.

## Tools & Profiles

`ERPNEXT_TOOL_PROFILE` defaults to `core` (18 high-frequency tools) to keep multi-instance client context lean. Set `ERPNEXT_TOOL_PROFILE=full` (or `--profile full`) to expose all 22 tools.

| Profile | Category | Tools |
| --- | --- | --- |
| `core` (18) | Connection & Discovery | `erpnext_config_status`, `erpnext_health_check`, `erpnext_resolve_doctype`, `erpnext_doctype_schema` |
| `core` (18) | Read & Reports | `erpnext_doc_list` (`parent`, `group_by`, `count_only`), `erpnext_doc_get` (`fields`, `child_tables`), `erpnext_report_run` (`max_rows`, `offset`, `columns_only`) |
| `core` (18) | Mutations & Batch | `erpnext_doc_create`, `erpnext_doc_update` (`child_ops`, `field_artifacts`), `erpnext_doc_submit`, `erpnext_doc_cancel`, `erpnext_doc_delete`, `erpnext_doc_batch_update` |
| `core` (18) | Generic API & Plans | `erpnext_call_method`, `erpnext_api_request`, `erpnext_plan_execute` |
| `core` (18) | Complete Artifacts | `erpnext_result_read` (UTF-8 default, `/data[0:50]` slicing, `dest_path` export), `erpnext_input_from_file` |
| `full` (+4) | Inspection & Low-Level Batch | `erpnext_plan_inspect`, `erpnext_plan_list`, `erpnext_batch_prepare`, `erpnext_input_upload` |

The server also registers two MCP Resource Templates (`erpnext://{doctype}/{name}`, `erpnext://schema/{doctype}`) and three MCP Prompts (`inspect_document`, `safe_change_checklist`, `troubleshoot_permission_403`).

## Key Configuration

| Variable | Purpose | Default |
| --- | --- | --- |
| `ERPNEXT_ENV_FILE` | Explicit path to target `.env` file (errors if missing; never falls back) | cwd `.env` |
| `ERPNEXT_URL` | ERPNext base URL (`http://` or `https://`, no userinfo/query) | Required |
| `ERPNEXT_API_KEY` / `ERPNEXT_API_SECRET` | Frappe token authentication | Required unless Bearer set |
| `ERPNEXT_ACCESS_TOKEN` | OAuth Bearer token (takes precedence over API key/secret) | Empty |
| `ERPNEXT_SITE` | Optional `X-Frappe-Site-Name` header for multi-site deployments | Empty |
| `ERPNEXT_ENV_LABEL` | Watermark label attached to receipts and plans (e.g. `prod`, `test`) | Empty |
| `safe_mode` | `0` (direct), `1` (confirm sensitive/batches/unknown RPCs), `2` (confirm all writes) | `0` |
| `ERPNEXT_TOOL_PROFILE` | `core` (18 tools) or `full` (22 tools) | `core` |
| `ERPNEXT_STATE_DIR` | Directory for isolated `state-<hash8>.sqlite3` WAL databases | `.mcp-state` |
| `ERPNEXT_INLINE_RESULT_BYTES` | Inline JSON threshold before storing in ephemeral artifact | `32768` |
| `ERPNEXT_ARTIFACT_TTL_HOURS` | Automatic TTL garbage collection for ephemeral read caches | `24` |
| `ERPNEXT_ALLOWED_LOCAL_ROOTS` | Controlled directory roots for `erpnext_input_from_file` and `dest_path` export | Env file directory / cwd |

See [`.env.example`](.env.example) for transport, timeout, connection pool, and cache limits.

## Documentation

| Task | Guide |
| --- | --- |
| Configure Claude, Codex, multi-site instances, or Streamable HTTP | [Client setup](docs/client-setup.md) |
| Use `child_ops`, `field_artifacts`, batching, slicing, and recovery | [Usage and operations](docs/usage.md) |
| Review supported Frappe v1/v2 HTTP contracts and safety boundaries | [API coverage](docs/api-coverage.md) |

## Development

```powershell
go test -race -count=1 ./...
go vet ./...
$env:CGO_ENABLED = "0"
go build -trimpath -ldflags="-s -w" -o erpnext-mcp.exe ./cmd/erpnext-mcp
```

CI runs `go test -race ./...`, `go vet ./...`, and `CGO_ENABLED=0` cross-compilation (`windows/amd64`, `linux/amd64`, `darwin/arm64`) on Ubuntu and Windows. Built with the [Official MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk) and [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) for the [Frappe HTTP API](https://docs.frappe.io/framework/user/en/api/rest).
