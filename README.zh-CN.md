<div align="center">

# ERPNext MCP

[![语言：Go 1.26](https://img.shields.io/static/v1?label=%E8%AF%AD%E8%A8%80&message=Go%201.26&color=00ADD8&style=flat-square&logo=go&logoColor=white)](https://go.dev/)
[![协议：官方 Go MCP SDK](https://img.shields.io/static/v1?label=%E5%8D%8F%E8%AE%AE&message=Go%20MCP%20SDK&color=2563EB&style=flat-square)](https://github.com/modelcontextprotocol/go-sdk)
[![状态库：SQLite WAL（无 CGO）](https://img.shields.io/static/v1?label=%E7%8A%B6%E6%80%81%E5%BA%93&message=SQLite%20WAL%20%28CGO%3D0%29&color=003B57&style=flat-square&logo=sqlite&logoColor=white)](https://pkg.go.dev/modernc.org/sqlite)
[![Frappe API v1 与 v2](https://img.shields.io/static/v1?label=Frappe%20API&message=v1%20%2F%20v2&color=0089FF&style=flat-square)](docs/api-coverage.md)
[![传输方式：stdio 与 Streamable HTTP](https://img.shields.io/static/v1?label=%E4%BC%A0%E8%BE%93%E6%96%B9%E5%BC%8F&message=stdio%20%2F%20Streamable%20HTTP&color=10B981&style=flat-square)](#快速开始)
[![Stars](https://img.shields.io/github/stars/Cec1c/ERPNext-MCP?style=flat-square&label=stars)](https://github.com/Cec1c/ERPNext-MCP/stargazers)

面向 AI Agent 的单二进制 Go 版 ERPNext / Frappe MCP 服务，提供原生 v1/v2 HTTP API 调用、非超管中英文元数据反查、子表行级安全 Patch 以及 SQLite WAL 不可变计划护栏。

[English](README.md) ｜ [快速开始](#快速开始) ｜ [工具与档位](#工具与档位) ｜ [客户端配置](docs/client-setup.md) ｜ [使用文档](docs/usage.md)

</div>

> [!NOTE]
> `1.0.0` 为纯 Go（`CGO_ENABLED=0`）重写版本，基于官方 MCP Go SDK 与 `modernc.org/sqlite` 构建，彻底消除 Python 虚拟环境冷启动耗时与 Windows `uv` 文件锁冲突（error 32）。原 Python 0.2 实现已归档在标签 [`v0.2.1-python`](https://github.com/Cec1c/ERPNext-MCP/tree/v0.2.1-python) 与分支 `legacy/python-0.2`。

## 能做什么

- **原生调用 Frappe REST v1/v2 与 RPC，无需维护 MCP 白名单。** 直接访问标准与自定义 DocType、子表、Query Report、文件上传下载以及自定义 `@frappe.whitelist()` 方法；ERPNext 自身权限体系与服务端白名单规则继续生效。
- **非超管兼容的元数据与中英文反查。** `erpnext_doctype_schema` 改走 Frappe 原生 `frappe.desk.form.load.getdoctype`，普通业务账号无需 `DocType` / `Custom Field` 系统表权限即可获取已合并 `Custom Field` 与 `Property Setter` 的精简双语 Schema、用户真实权限及字段级 `can_read` / `can_write`；`erpnext_resolve_doctype` 支持按中英文关键词模糊反查当前账号可访问的 DocType。
- **读写统一错误解包与 HTTP 403 语义分诊。** 无论响应体是否超过 32 KB，失败调用始终内联解包 Frappe 嵌套 `_server_messages`（`error_summary`、`exception_type`、`errors`、`warnings`）；403 响应自动细分 `doctype_not_found_or_misspelled`、`field_not_permitted`、`child_table_requires_parent` 与 `permission_denied` 并附带自救建议，避免弱模型误判“没权限”。
- **子表行级 Patch、字段级 Diff 与 SHA-256 读回验真。** `erpnext_doc_update` 支持 `child_ops`（`append`、`update_by_name`、`delete_by_name`），无需全表覆写即可安全改单行明细；长脚本/模板可通过 `erpnext_input_from_file` 与 `field_artifacts` 绑定字段，并在写后 `_readback` 自动比对内容 SHA-256。
- **按身份自动隔离的 SQLite WAL 与 TTL 自动清理。** 每个目标凭据指纹独立落盘 `state-<hash8>.sqlite3`，开启 WAL 与 O(1) 增量容量计数，只读大响应缓存默认 24 小时自动 GC，同时完整保留不可变计划、执行回执与持久上传产物。

## 快速开始

从源码构建仅需 **Go 1.26+**（无需 C 编译器，`CGO_ENABLED=0`）：

```powershell
git clone https://github.com/Cec1c/ERPNext-MCP.git
cd ERPNext-MCP
$env:CGO_ENABLED = "0"
go build -trimpath -ldflags="-s -w" -o erpnext-mcp.exe ./cmd/erpnext-mcp
```

Linux / macOS：

```bash
git clone https://github.com/Cec1c/ERPNext-MCP.git
cd ERPNext-MCP
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o erpnext-mcp ./cmd/erpnext-mcp
```

### 1. 生成 `.env` 与客户端配置片段

使用内置向导写入 `0600` 权限的 `.env` 文件、打印可直接粘贴的 `mcp.json` 片段，并可选执行只读连通性测试：

```powershell
.\erpnext-mcp.exe setup --url https://your-erpnext.example.com --api-key YOUR_KEY --api-secret YOUR_SECRET --env-label test --safe-mode 0 --test
```

也可以手动复制 [`.env.example`](.env.example) 为 `.env`。支持通过 `ERPNEXT_ACCESS_TOKEN` 使用 OAuth Bearer Token（优先级高于 API Key/Secret）。

### 2. 以 stdio（默认）或 Streamable HTTP 启动

```powershell
# 默认 stdio 传输（适配 Claude Desktop、Codex、Cursor、Windsurf 等客户端）
.\erpnext-mcp.exe

# Streamable HTTP 传输（默认仅监听回环地址，支持请求头 Authorization 透传）
.\erpnext-mcp.exe serve --transport http --listen 127.0.0.1:8080

# 严格只读在线自检与 Error Log +0 校验
$env:ERPNEXT_ENV_FILE = "C:\path\to\.env.test"
.\erpnext-mcp.exe smoke --expect-url https://your-erpnext.example.com
```

参考 [mcp.json](mcp.json) 配置 MCP 客户端，替换为绝对路径并为每个站点显式设置 `ERPNEXT_ENV_FILE`。连接后调用 `erpnext_config_status`，无需访问网络即可确认版本 `1.0.0`、`safe_mode`、`tool_profile`、目标地址与隔离状态库路径。

## Safe Mode

Safe Mode 控制写操作是直接执行，还是先冻结为不可变计划（`plan_id` + `request_sha256` + 原子 `claim()`）待确认后再执行。

| 操作类型 | `safe_mode=0`（默认） | `safe_mode=1` | `safe_mode=2` |
| --- | --- | --- | --- |
| 已知只读操作（列表、详情、Schema、只读 RPC） | 直接执行（不写 `plans`） | 直接执行（不写 `plans`） | 直接执行（不写 `plans`） |
| 普通草稿新建 / 更新 | 直接执行（默认携带 `modified` 乐观锁） | 预检后直接执行 | 准备计划 → 确认一次 → 执行 |
| 删除、提交/取消、敏感 DocType、子表变更、批量写入、未知 RPC | 直接执行（保留执行回执） | 准备计划 → 确认一次 → 执行 | 准备计划 → 确认一次 → 执行 |
| 输入完整性（`expected_lengths`、SHA-256）、`field_diff`、读回验真 | 开启 | 开启 | 开启 |

> [!IMPORTANT]
> `safe_mode=0` 为默认档位；即使在 `0` 档位下，`erpnext_doc_update` 默认仍会读取并锁定 Frappe `modified` 时间戳以防并发覆盖（除非显式传 `force=true`）。正式环境建议配置 `safe_mode=1`（或 `2`）并设置 `ERPNEXT_ENV_LABEL=prod`，确保每次计划与回执带有目标水印。`dry_run=true` 属于结构/链接预检与字段 Diff 预览，不代表服务端总账或钩子事务模拟。

需要确认时的执行流程：

1. 调用写工具（或传 `dry_run=true`），获取 `plan_id`、`request_sha256`、`target`、`env_label`、`field_diff` 与 `child_table_changes`。
2. 向用户完整展示本次目标与变更范围，就该计划或批次确认一次。
3. 将 `plan_id`、`request_sha256` 及用户实际确认文本传给 `erpnext_plan_execute`。
4. 已准备的计划不可因配置降级绕过确认、不可跨凭据身份执行；遇超时或断连记为 `unknown` 态，绝不自动重试。

> [!TIP]
> 非超管账号排查单据与字段时，请始终使用 `erpnext_resolve_doctype` 和 `erpnext_doctype_schema`，不要直接查询系统表 `DocType` 或 `Custom Field`；查询子表时请在 `erpnext_doc_list` 中传入 `parent="<父DocType>"`。

## 工具与档位

`ERPNEXT_TOOL_PROFILE` 默认为 `core`（18 个高频通用工具），多实例同时挂载时显著降低上下文 Schema 体积；设置为 `full`（或 `--profile full`）可启用全部 22 个工具。

| 档位 | 分组 | 工具列表 |
| --- | --- | --- |
| `core`（18） | 连接与发现 | `erpnext_config_status`、`erpnext_health_check`、`erpnext_resolve_doctype`、`erpnext_doctype_schema` |
| `core`（18） | 查询与报表 | `erpnext_doc_list`（支持 `parent`、`group_by`、`count_only`）、`erpnext_doc_get`（支持 `fields`、`child_tables` 裁剪）、`erpnext_report_run`（支持 `max_rows`、`offset`、`columns_only`） |
| `core`（18） | 写入与批量 | `erpnext_doc_create`、`erpnext_doc_update`（支持 `child_ops`、`field_artifacts`）、`erpnext_doc_submit`、`erpnext_doc_cancel`、`erpnext_doc_delete`、`erpnext_doc_batch_update` |
| `core`（18） | 通用 API 与计划 | `erpnext_call_method`、`erpnext_api_request`、`erpnext_plan_execute` |
| `core`（18） | 完整产物读写 | `erpnext_result_read`（默认 UTF-8、支持 `/data[0:50]` 切片与 `dest_path` 落盘导出）、`erpnext_input_from_file` |
| `full`（+4） | 审阅与底层批处理 | `erpnext_plan_inspect`、`erpnext_plan_list`、`erpnext_batch_prepare`、`erpnext_input_upload` |

同时提供 2 个 MCP Resource 模板（`erpnext://{doctype}/{name}`、`erpnext://schema/{doctype}`）与 3 个 MCP Prompt（`inspect_document`、`safe_change_checklist`、`troubleshoot_permission_403`）。

## 主要配置项

| 环境变量 | 用途 | 默认值 |
| --- | --- | --- |
| `ERPNEXT_ENV_FILE` | 显式指定目标 `.env` 文件路径（缺失直接报错，绝不静默回退） | 当前目录 `.env` |
| `ERPNEXT_URL` | ERPNext 站点基础地址（`http://` 或 `https://`，不含凭据和查询参数） | 必填 |
| `ERPNEXT_API_KEY` / `ERPNEXT_API_SECRET` | Frappe API Token 鉴权 | 未配 Bearer 时必填 |
| `ERPNEXT_ACCESS_TOKEN` | OAuth Bearer Token（优先于 API Key/Secret） | 空 |
| `ERPNEXT_SITE` | 多站点部署时固定的 `X-Frappe-Site-Name` 请求头 | 空 |
| `ERPNEXT_ENV_LABEL` | 附加到回执与计划的目标水印（如 `prod`、`test`） | 空 |
| `safe_mode` | `0`（直通）、`1`（敏感/批量/未知 RPC 确认）、`2`（全部写操作确认） | `0` |
| `ERPNEXT_TOOL_PROFILE` | `core`（18 工具）或 `full`（22 工具） | `core` |
| `ERPNEXT_STATE_DIR` | 隔离 SQLite 状态库（`state-<hash8>.sqlite3`）目录 | `.mcp-state` |
| `ERPNEXT_INLINE_RESULT_BYTES` | 内联 JSON 字节阈值，超限存入临时产物 | `32768` |
| `ERPNEXT_ARTIFACT_TTL_HOURS` | 只读临时响应产物的 TTL 自动清理小时数 | `24` |
| `ERPNEXT_ALLOWED_LOCAL_ROOTS` | `erpnext_input_from_file` 与 `dest_path` 导出的受控本地根目录 | env 文件目录 / 当前目录 |

更多传输、超时、连接池与缓存配置项见 [`.env.example`](.env.example)。

## 文档

| 任务 | 文档 |
| --- | --- |
| 配置 Claude、Codex、多站点隔离或 Streamable HTTP | [客户端配置](docs/client-setup.md) |
| 使用 `child_ops`、`field_artifacts`、批量更新、切片与故障恢复 | [使用与运维](docs/usage.md) |
| 了解支持的 Frappe v1/v2 HTTP 契约与安全边界 | [API 覆盖说明](docs/api-coverage.md) |

## 开发与验证

```powershell
go test -race -count=1 ./...
go vet ./...
$env:CGO_ENABLED = "0"
go build -trimpath -ldflags="-s -w" -o erpnext-mcp.exe ./cmd/erpnext-mcp
```

CI 在 Ubuntu 与 Windows 上执行 `go test -race ./...`、`go vet ./...` 以及三平台无 CGO 交叉编译（`windows/amd64`、`linux/amd64`、`darwin/arm64`）。基于[官方 Go MCP SDK](https://github.com/modelcontextprotocol/go-sdk) 与 [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) 构建，对接 [Frappe HTTP API](https://docs.frappe.io/framework/user/en/api/rest)。
