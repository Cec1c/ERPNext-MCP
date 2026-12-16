# MCP Client Setup & Multi-Site Configuration

## Single-Binary Startup

ERPNext-MCP `1.0.0` compiles to a standalone `CGO_ENABLED=0` binary (`erpnext-mcp.exe` on Windows, `erpnext-mcp` on macOS/Linux) with no Python virtual environment, package manager sync step, or runtime file locks.

Build from source:

```powershell
$env:CGO_ENABLED = "0"
go build -trimpath -ldflags="-s -w" -o C:\tools\erpnext-mcp\erpnext-mcp.exe ./cmd/erpnext-mcp
```

Run the interactive setup wizard to generate an `.env` file and ready-to-paste `mcp.json`:

```powershell
C:\tools\erpnext-mcp\erpnext-mcp.exe setup --env-file C:\tools\erpnext-mcp\.env.test --env-label test --test
```

## Portable `mcp.json` (Claude Desktop / Cursor / Windsurf)

Use absolute paths and one explicit `ERPNEXT_ENV_FILE` per target instance. See [mcp.json](../mcp.json):

```json
{
  "mcpServers": {
    "erpnext_test": {
      "command": "/absolute/path/to/erpnext-mcp",
      "args": [],
      "env": {
        "ERPNEXT_ENV_FILE": "/absolute/path/to/.env.test"
      }
    },
    "erpnext_prod": {
      "command": "/absolute/path/to/erpnext-mcp",
      "args": [],
      "env": {
        "ERPNEXT_ENV_FILE": "/absolute/path/to/.env.production"
      }
    }
  }
}
```

## Codex (`config.toml`) Dual-Instance Example

Keep `erpnext_test` and `erpnext_prod` as separate MCP instances rather than switching sites via a tool argument. Each instance runs with its own `ERPNEXT_ENV_FILE`, target watermark (`ERPNEXT_ENV_LABEL`), Safe Mode tier (`0` for test, `1` or `2` for prod), and automatically isolated SQLite WAL database (`state-<identity8>.sqlite3`):

```toml
[mcp_servers.erpnext_test]
command = "C:/tools/erpnext-mcp/erpnext-mcp.exe"
args = []

[mcp_servers.erpnext_test.env]
ERPNEXT_ENV_FILE = "C:/tools/erpnext-mcp/.env.test"

[mcp_servers.erpnext_prod]
command = "C:/tools/erpnext-mcp/erpnext-mcp.exe"
args = []

[mcp_servers.erpnext_prod.env]
ERPNEXT_ENV_FILE = "C:/tools/erpnext-mcp/.env.production"
```

With the default `ERPNEXT_TOOL_PROFILE=core` (18 tools per instance), mounting both `test` and `prod` exposes 36 compact tools total.

### Target Safety Guarantees

- **No silent fallback:** If `ERPNEXT_ENV_FILE` points to a missing file, the server returns an error instead of falling back to `.env`.
- **Env-file precedence & hot reload:** Values in the env file override stale process environment variables, and edits to the env file are automatically reloaded when its modification timestamp changes.
- **Offline config verification:** Call `erpnext_config_status` immediately after connecting to verify `version=1.0.0`, `target`, `env_label`, `safe_mode`, `tool_profile`, and `state_db` without contacting ERPNext.

## Streamable HTTP Transport

Start the server in Streamable HTTP mode:

```bash
./erpnext-mcp serve --transport http --listen 127.0.0.1:8080
```

- Endpoint: `http://127.0.0.1:8080/mcp`
- Pass `--stateless` if deploying behind a stateless load balancer.
- Optional per-request header pass-through: if a client sends `Authorization: Bearer <token>` or `Authorization: token <key>:<secret>` (and optional `X-Frappe-Site-Name`), ERPNext-MCP derives an isolated credential identity and isolated SQLite state DB for that caller. Otherwise it uses the configured `.env` credentials.
- Non-loopback bindings print a security warning to stderr; always terminate TLS and authenticate callers in the hosting layer when binding beyond loopback.
