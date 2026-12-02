# WorkBuddy 连接器（灵感画布）

面向 WorkBuddy 开放平台上架用的连接器交付物，以及它对应的服务端设计。

- 提交包：`workbuddy-canvas/`（只放审核要的 5 类文件，不要塞其他东西）
- 目标：公网用户，**必须完成灵感账号授权**后才能操作自己的画布
- 能力面：画布全流程（读画布 → 改节点连线 → 搭分镜 → 报价 → 生成 → 查任务）

## 目录

```
connector/
├── README.md                       本文件：认证与 MCP 服务端设计
└── workbuddy-canvas/               提交给 WorkBuddy 审核的包
    ├── connector-meta.json         元信息 + server_auth
    ├── mcp.json                    MCP Server 连接参数
    ├── icon.svg                    市场图标
    └── skills/lingan-canvas/
        └── SKILL.md                AI 使用说明（工具清单与工作流）
```

## 一、认证：OAuth（`auth_mode: "server-side"`）

选 `mcp_oauth`（动态注册），不手工交换 client_secret；授权与 token 由 WorkBuddy 云端托管，端侧不持有灵感 token。

WorkBuddy 云端会依次做：元数据发现 → 动态注册客户端 → 打开浏览器授权 → 换取并托管 Token。我们需要实现这 5 个端点（全部 HTTPS）：

| 端点 | 方法 | 返回/行为 |
| --- | --- | --- |
| `/.well-known/oauth-protected-resource` | GET | `resource`、`authorization_servers`、`scopes_supported` |
| `/.well-known/oauth-authorization-server` | GET | `issuer`、`authorization_endpoint`、`token_endpoint`、`registration_endpoint`、`code_challenge_methods_supported: ["S256"]` |
| `/oauth/register` | POST | RFC 7591 动态注册，返回 `client_id`、`token_endpoint_auth_method: "none"` |
| `/oauth/authorize` | GET | 校验登录态 → 同意页 → 302 回 `redirect_uri?code=&state=` |
| `/oauth/token` | POST | `authorization_code`（校验 PKCE S256）与 `refresh_token` |

补充约定：

- 资源带路径时同时提供 `/.well-known/oauth-protected-resource/api/mcp`（RFC 9728 的路径形式），两种都返回同一份元数据。
- 未认证请求返回 `401`，且 `WWW-Authenticate: Bearer resource_metadata="https://<域名>/.well-known/oauth-protected-resource"`。
- 授权页复用现有 Cookie 会话：未登录先跳画布登录页，登录后回到同意页；同意页展示申请的三项权限。
- scope 就三项：`canvas.read`、`canvas.write`、`canvas.generate`，按工具归属校验，不给通配。
- access token 有效期 2 小时，refresh token 30 天；两者都只存哈希，明文只在签发时返回一次。
- 授权服务端要加白：`client_name` 放行 `WorkBuddy Connector` 与 `CodeBuddy`，域名放行 `*.workbuddy.cn`、`*.codebuddy.cn`、`*.workbuddy.ai`、`copilot.tencent.com`、`staging-codebuddy.tencent.com`（通配符需支持多级子域名）。

## 二、MCP Server

- 传输：`streamableHttp`，单端点 `POST /api/mcp`，返回 `application/json`（不强制 SSE 流）。
- 鉴权：`Authorization: Bearer <access_token>` → 解析到用户 → 注入 `canvasId` 归属校验，与网页端 `canvasProjectForUser` 同一套规则。
- 方法：`initialize`、`notifications/initialized`、`ping`、`tools/list`、`tools/call`。`initialize` 返回 `protocolVersion`、`capabilities.tools`、`serverInfo`。
- 工具名与画布内 Agent 保持一致，参数 = `canvasId` + 现有工具 schema，避免两套语义。

| MCP 工具 | 复用实现 | scope |
| --- | --- | --- |
| `list_canvases` | `svc.UserCanvasProjectsPage` | read |
| `create_canvas` | **新增** `svc.CreateCanvasProject` | write |
| `canvas_get_state` | `svc.CLICanvasState` | read |
| `canvas_list_node_types` | `svc.CLICanvasTool` | read |
| `canvas_read_storyboard` / `canvas_read_batch_table` | `svc.CLICanvasTool` | read |
| `canvas_inspect_image` / `canvas_inspect_media` | `svc.CLICanvasTool` | read |
| `model_list` | `svc.CLICanvasTool` | read |
| `task_get` | `svc.CLICanvasTool` | read |
| `canvas_apply_ops` | `svc.CLICanvasTool` → `CLIApplyCanvasOps` | write |
| `canvas_create_storyboard` / `canvas_edit_storyboard` | `svc.CLICanvasTool` | write |
| `canvas_edit_batch_table` / `canvas_arrange_nodes` | `svc.CLICanvasTool` | write |
| `quote_media` | `svc.CLIQuoteMedia` | read |
| `generate_media` / `image_layer_split` | `svc.CLICanvasTool` | generate |

错误约定：业务失败返回 `isError: true` 与可读文案，`code` 沿用现有错误码；`401` 统一映射为 `AUTH_REQUIRED`，`403` 映射为 `SCOPE_DENIED`，画布归属不符映射为 `CANVAS_NOT_FOUND`（不暴露存在性）。

## 三、服务端实现

代码已经落地在仓库里，按分层放置：

| 位置 | 职责 |
| --- | --- |
| `backend/internal/oauthserver/` | OAuth 协议部分：元数据、PKCE 校验、密钥生成、scope 归一化，不碰数据库 |
| `backend/internal/mcp/` | JSON-RPC 分发、版本协商、工具结果包装、错误遮蔽 |
| `backend/internal/app/connector_oauth.go` | 注册、授权、换票、令牌解析 |
| `backend/internal/app/connector_mcp.go` | 工具注册表与分发，`create_canvas` 的建空画布实现 |
| `backend/internal/handler/connector.go` | 路由、同意页、Bearer 校验、MCP 端点 |
| `backend/internal/repository/connector_oauth.go` | 客户端、授权码、令牌的持久化与"取用即作废" |
| `backend/internal/model/models_connector.go` | 三张表的模型（Schema 115） |

关键行为：

- 授权码只存哈希，消费用带条件的 `UPDATE`，并发换票只有一个成功。
- refresh 刷新即轮换，旧 refresh token 立刻作废。
- 令牌在仓储层过滤过期与撤销，`ConnectorUserForToken` 再校验账号状态，停用账号立即失效。
- 未认证请求返回 `401` + `WWW-Authenticate: Bearer resource_metadata=...`。
- 工具错误映射成稳定错误码，未分类错误不把原始文案交给模型。

测试覆盖：`internal/oauthserver`（PKCE、scope）、`internal/mcp`（版本协商、通知、错误遮蔽）、`internal/app`（授权码流程、刷新轮换、scope 越权、建画布读状态）、`internal/handler`（同意页 → 换票 → `tools/list` → `tools/call` 全链路）。


## 四、上线清单（生产域名 `https://linggan.mnix.cn`）

1. 域名已写入 `connector-meta.json` 的 `server_url` 与 `mcp.json` 的 `url`，两处都是 `https://linggan.mnix.cn/api/mcp`。换域名时两处一起改。
2. **`CANVAS_PUBLIC_BASE_URL=https://linggan.mnix.cn`**：OAuth 元数据里的 `issuer`、`authorization_endpoint`、`token_endpoint` 都由它派生，留空会拼出容器内网地址，客户端直接发现失败。
3. **nginx 要放行两条根路径**：`/.well-known/` 与 `/oauth/`。仓库 `nginx.conf` 已加 `^~` 前缀代理，落到 `location /` 会回退成 SPA 的 index.html，客户端只会拿到 HTML。
4. **宿主机 nginx 要放行 `/.well-known/`**：生产上 web 容器发布在 `127.0.0.1:3001 -> 3000`，宿主机 nginx 做 TLS 终结。它默认带了一条 `location ^~ /.well-known { root ...; }`（配 HTTPS 证书时常见），会把这个前缀截走，表现为 `/.well-known` 301、`/.well-known/` 403、`/.well-known/oauth-authorization-server` 404，而 `/.well-know` 却能拿到 SPA。要在宿主机 nginx 里改成转发到容器，并保留 acme-challenge：

   ```nginx
   location ^~ /.well-known/acme-challenge/ {
       root /var/www/letsencrypt;
   }

   location ^~ /.well-known/ {
       proxy_pass http://127.0.0.1:3001;
       proxy_set_header Host $host;
       proxy_set_header X-Forwarded-Proto $scheme;
       proxy_set_header X-Real-IP $remote_addr;
       proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
   }
   ```

   nginx 取最长前缀匹配，所以 `acme-challenge` 仍走静态目录，只有 OAuth 元数据进容器。改完 `nginx -t && nginx -s reload`。排查时先直连容器确认：`curl -s http://127.0.0.1:3001/.well-known/oauth-authorization-server`。
5. 完成授权服务端加白（client_name 与 5 条域名）。
6. 部署后逐条验证：
   ```bash
   curl -s https://linggan.mnix.cn/.well-known/oauth-authorization-server
   curl -s https://linggan.mnix.cn/.well-known/oauth-protected-resource/api/mcp
   curl -s -X POST https://linggan.mnix.cn/oauth/register \
     -H 'Content-Type: application/json' \
     -d '{"client_name":"WorkBuddy Connector","redirect_uris":["https://cloud.workbuddy.cn/connector/callback"]}'
   curl -si -X POST https://linggan.mnix.cn/api/mcp \
     -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | head -12
   ```
   最后一条应为 `401` 且带 `WWW-Authenticate: Bearer resource_metadata="..."`。
7. 用真实账号跑通：连接 → 授权 → `list_canvases` → `canvas_get_state` → `canvas_apply_ops` → `quote_media` → `generate_media` → `task_get`。
8. 自查 `connector-meta.json` 必填项、`source` 唯一、图标可辨、无硬编码密钥，然后打包提交审核。审核通过只是「待发布」，还要手动点发布才上架。

服务类目选「工具 → 图片处理」（官方口径含图片/音频/视频制作与剪辑），个人主体也开放，不需要额外资质。

## 五、版本

`minWorkbuddyVersion` 定 `4.24.0`：`server_auth`（云端 OAuth）与 `name_zh` / `examples_zh` 都从这个版本起生效，低于该版本的客户端不会展示本连接器。
