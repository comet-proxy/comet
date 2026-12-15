# comet 架构设计文档

> comet：一个只做 GitHub Copilot 反向代理的 Go 程序。零运行时依赖的单静态二进制、流式透传、低内存。
> 本文描述 comet 当前的架构：文件布局、关键类型与函数签名、数据流、配置面，以及每个设计选择的理由和所依据的上游行为，不含实现代码。

---

## 0. 设计依据

结论来自两个参考项目和线上运行事实，下文每个决定都可追溯到这里。

| 事实 | 来源 |
|---|---|
| Copilot 在同一个 API 主机上原生提供三种协议：`/chat/completions`、`/responses`、`/v1/messages`；主机地址不带 `/v1` | Astra-Gate `catalog.json` 的 `github-copilot-subscription` 模板、`SubscriptionOAuth.cs` 注释 |
| `/models` 的每一行带 `supported_endpoints`，取值有 `/chat/completions`、`/responses`、`ws:/responses`、`/v1/messages` | Astra-Gate `ProviderProbe.SupportedProtocols` |
| 模型按协议分家：GPT 系只走 Responses，Claude 系走 Messages；把 Claude 发到 `/responses` 会得到 `model_not_supported` | Astra-Gate `GatewayRouter.SelectEndpoint`、`PromptCacheKeys.cs` |
| Copilot 的 Claude 模型名是点号版本（`claude-haiku-4.5`），Anthropic 客户端发的是横线版本加日期后缀，Claude Code 还会加 `[1m]` | Astra-Gate `CopilotModelIds.cs` |
| 换 token：`GET https://api.github.com/copilot_internal/v2/token`，`Authorization: token <gh>`，返回 `{token, expires_at, refresh_in, endpoints:{api}, sku}`；缺少 Editor-* 身份头会被拒，错误体可能是纯文本 | Astra-Gate `OAuthClient.CopilotTokenAsync`；生产运行经验 |
| 推理用 CLI 身份即可：`Copilot-Integration-Id: copilot-developer-cli`，外加每请求的 `X-Request-Id`、`X-Interaction-Id`、`X-Agent-Task-Id`（三者同值）、`OpenAI-Intent: conversation-agent`、`X-Interaction-Type: conversation-agent`；客户端自己发了就用客户端的 | Astra-Gate `CopilotCliHeaders.cs` 及其测试 |
| 模型列表请求带 `OpenAI-Intent: model-access` | Astra-Gate `catalog.json` 的 `modelListEndpoint` |
| 额度：`GET https://api.github.com/copilot_internal/user` 返回 `quota_snapshots.{chat,premium_models,premium_interactions}`、`quota_reset_date`、`copilot_plan`、`login`、`endpoints.api` | Astra-Gate `SubscriptionQuotaService.ProbeCopilotAsync`；生产运行经验 |
| Copilot 没有 count_tokens | Astra-Gate `TokenEstimator.cs` |
| Responses 的 401 `...does not belong to this connection` 是请求里的旧 `encrypted_content` 造成的，与凭据无关；去掉它重发即 200 | Astra-Gate `.agents/memory/copilot-responses-item-ids.md` |
| Copilot 的 Responses 流里同一个 output item 的 id 在各事件中不一致，Codex 会把文本显示两遍 | Astra-Gate `ResponsesItemIds.cs` |
| Copilot 的 Gemini 模型：`stop` 是字符串回 400（列表可以）；没有 `tools` 却带 `tool_choice` 回 400 | Astra-Gate `copilot-gemini-rejects-string-stop.md`、`ChatCodec.cs` |
| `github_pat_` 换不了 token（404），只能直接当 Bearer，且必须用 `copilot-developer-cli`；402 是月度高级额度用完；chat 只收 `text` 与 `image_url` | 线上运行事实；生产运行经验 |
| `X-Initiator`：最后一条消息不是 user 时发 `agent`，不计一次高级请求 | 生产运行经验 |

---

## 1. 目标与非目标

### 目标
1. 把客户端自己的 GitHub 账号的 Copilot 订阅以 OpenAI / Anthropic 兼容接口暴露出来：每个客户端把自己的 GitHub token 当作 API key 发来，请求只用这个 token 对应的账号。
2. 产物零运行时依赖：`CGO_ENABLED=0` 出单个静态二进制，不链接 libc，也不加载动态库。可以引入纯 Go 的第三方模块，但要确实值得；目前只用标准库。
3. 1 vCPU / 512MB 的 VPS 上稳定承载 200 条并发流，常驻内存小于 60MB（不含在途请求体）。
4. 零配置就能跑：服务端不需要任何 token、key 或文件，全部配置都有默认值。
5. comet 自己不做鉴权、不保存凭据：token 是否有效、账号有没有 Copilot，由 GitHub 和 Copilot 判断（见 2.4）。

### 非目标
- 不接任何其它上游，不做多 provider 抽象。
- 不做通用协议互转。唯一例外是 Gemini 兼容层，见第 11 节。
- 不做管理界面、数据库、计费、用户体系、按 key 限流。唯一按账号的限制是并发上限（`COMET_ACCOUNT_CONCURRENCY`，默认关闭，见 6.5）：它只保证一个客户端占不满全部并发名额，不限速率，也不是配额。
- 不做号池：不在多个账号之间分配请求、不跨账号换号、不做冷却。上游的 402、429 等错误原样交给客户端。
- 不终结 TLS；公网暴露由前置的 Caddy、nginx 或 CDN 负责。
- 不代理 Copilot 的补全（`/v1/engines/...`）、图像生成、WebSocket Responses。
- 不接受直接导入的 Copilot 短时令牌（`tid=...`），它不能续期，对常驻服务没有意义。

---

## 2. 对外 API

### 2.1 端点表

三种协议全部原生透传，因为 Copilot 自己就提供这三种协议，透传没有编解码成本，也不会有翻译造成的语义损失。

| 客户端路径 | 上游路径（相对账号的 `endpoints.api`） | 处理方式 |
|---|---|---|
| `POST /v1/chat/completions` | `/chat/completions` | 透传，少量字节级改写 |
| `POST /v1/responses` | `/responses` | 透传，少量字节级改写 |
| `POST /v1/messages` | `/v1/messages` | 透传，模型名规范化 |
| `POST /v1/messages/count_tokens` | 无 | 本地估算，因为 Copilot 没有这个接口 |
| `POST /v1/embeddings` | `/embeddings` | 透传 |
| `POST /v1/images/generations`、`POST /v1/images/edits` | `/v1/images/generations`、`/v1/images/edits` | 透传，只读 `model`（见 2.6）；`/v1/images/variations` 回 404 |
| `GET /v1/models` | `/models` | 返回该客户端账号缓存的目录（见 4.2） |
| `GET /copilot_internal/user` | GitHub `/copilot_internal/user` | 用请求里的 GitHub token 透传，状态码和响应体原样返回；也接受 `Authorization: token …`；还没验证过的 token 受首次检查上限约束（见 4.1） |
| `GET /healthz` | 无 | 不需要 token |
| `GET /stats`、`GET /metrics` | 无 | 不需要 token，内容不含任何凭据或单个账号的数据 |

每个路径同时接受不带 `/v1` 前缀的写法（`/chat/completions` 等），因为不少客户端的 base URL 填法不统一，兼容它只是多几条路由。

### 2.2 协议与模型不匹配时

模型目录记录每个模型的 `supported_endpoints`。客户端用了模型不支持的协议时，comet 直接回 400，并在消息里写明该模型支持哪些端点。例如：`model "gpt-x" is only served via /v1/responses on Copilot`。

端点位掩码（`endpointMask`）认得 chat、responses、messages、图片生成、图片编辑、embeddings；列了端点、但其中没有 comet 认得的行（`/v1/decisions` 之类）记为 `bitOther`。所以列了端点的行掩码从不为 0，只用于图片等端点的模型在 chat、responses、messages、Gemini 上都得到这个 400（消息写 `/v1/images/generations, /v1/images/edits` 或 `endpoints comet does not serve`）；只有没列 `supported_endpoints` 的行（掩码 0）仍然放行，交给上游。embeddings 端点不检查掩码。

Claude 系模型的 `supported_endpoints` 同时列出 `/v1/messages` 与 `/chat/completions`，所以它们在两种协议上都放行。

理由：不透明地翻译会让客户端拿到形状正确但语义有损的结果；明确的 400 让用户改一行配置就能走原生路径。

### 2.3 翻译层

只有一处：Gemini 兼容层，见第 11 节。

### 2.4 客户端凭据：客户端自己的 GitHub token

comet 没有自己的鉴权，也没有服务端的账号。每个客户端把自己的 GitHub token（`gho_`、`ghu_` 或 `github_pat_`）填在 API key 的位置，这个 token 就是该请求使用的 Copilot 账号。鉴权只发生在上游：GitHub 换 token 或 Copilot 推理时拒绝，就是鉴权失败。

- 接受的写法：`Authorization: Bearer <token>`、`x-api-key: <token>`、`api-key: <token>`。Anthropic 客户端用第二种。Gemini 路径另外接受 `x-goog-api-key` 与查询参数 `?key=`（见 11.2）。
- 请求里出现的所有值按顺序检查（Gemini 路径的 `x-goog-api-key`、`x-api-key`、`api-key`、`Authorization`、Gemini 路径的 `?key=`），取第一个带 GitHub token 前缀的。前缀之外的值（例如客户端默认填的 `sk-...`）直接忽略。
- 没有任何 GitHub token：回 401，消息 `send your GitHub token (gho_, ghu_ or github_pat_) as the API key`。
- GitHub 拒绝这个 token（换 token 或 `copilot_internal/user` 回 401、403、404，即 `errCredRejected`）：回 401，消息 `GitHub rejected the token, or the account has no Copilot access`。新 token 的第一个请求会先拉目录（顺带换 token，见 4.2），所以坏 token 通常在这一步就被发现。
- 为未验证的 token 向 GitHub 发的请求（首次检查：取凭据，即 `copilot_internal/user` 与换 token，以及 `/copilot_internal/user` 的透传）全进程同时最多 4 个（见 4.1）。5 秒内等不到名额：回 503，带 `Retry-After: 5`，消息 `server busy, retry later`，OpenAI、Anthropic 形状的 type 为 `overloaded_error`，Gemini 为 `UNAVAILABLE`。已验证的 token（GitHub 接受过、之后没有拒绝过）不受影响。新 token 的第一次检查因 GitHub 5xx、超时、网络错误失败后，30 秒内的请求不再拉目录，但要发往 Copilot 的请求仍要先取凭据，这一步同样是首次检查，在 `admit` 里做，拒绝时回的是同样的 503；取凭据因别的原因失败时回 502（`Copilot request failed: ...`，和处理函数自己取凭据失败时一样）。
- 401 按入口协议的错误形状输出（OpenAI、Anthropic 为 `authentication_error`，Gemini 为 `UNAUTHENTICATED`）。
- 监听地址不影响鉴权：回环与公网地址的行为相同。没有有效 GitHub token 的请求拿不到任何上游资源。
- 客户端的凭据头永远不原样转发给上游：OAuth token 只用于换 Copilot token；PAT 由 comet 按 3.1 放进上游请求的 `Authorization`。

### 2.5 comet 自己产生的错误

按入口协议选形状，状态码照常：
- OpenAI 端点：`{"error":{"message":"...","type":"...","code":"..."}}`
- Anthropic 端点：`{"type":"error","error":{"type":"...","message":"..."}}`

上游返回的错误体原样转发，不改写。

**错误文本不带内部信息**（`clienterr.go`）。comet 替客户端向 Copilot 或 GitHub 发请求失败时，Go 的网络错误里有本机的 IP 和端口、上游的地址，配了 `HTTPS_PROXY` 时还有代理的地址；文件和子进程的错误里有路径和命令行。comet 面向多个各带自己 token 的客户端，这些都不交给客户端：
- 客户端拿到的是按失败类别给的固定措辞（`clientErrText`）：经代理连不上、超时、域名解析失败、连不上、TLS 握手失败、连接中断，其余归为「请求失败」，并说明对方是 GitHub 还是 Copilot。状态码不变。
- comet 自己拼的、不含地址的文本可以原样给：固定的原因（`publicMsg`），以及 GitHub 或 Copilot 对客户端自己的 token 的应答，即状态码加错误体的前 200 字节（`statusError`），那是客户端自己的数据。
- 完整的错误只进日志（访问日志的 `err`，或事件行）。
- 适用于 dispatch 和 `admit` 的 502、`/copilot_internal/user`、联网搜索、Gemini 流内的错误事件、`fileData` 下载失败和视频转换失败的提示；流被截断时的措辞同理（5.8 的 `cutWords`）。

**账号并发超限的 429**（6.5）：带 `Retry-After: 1`，形状取各协议表示限流的那一种：OpenAI 端点是 `{"error":{"message":"...","type":"requests","param":null,"code":"rate_limit_exceeded"}}`，Anthropic 端点的 `type` 是 `rate_limit_error`，Gemini 入口是 `RESOURCE_EXHAUSTED`（11.10），`/v1/alpha/search` 用它自己的形状。它与 Copilot 自己的 429 在访问日志里可以区分：`tries=0`，`err="account concurrency limit"`，`/stats` 的 `features.account_conc_refused` 另有计数。


### 2.6 图片端点（`imagesapi.go`）

Copilot 目录里的 gpt-image 模型 `supported_endpoints` 为 `["/v1/images/generations","/v1/images/edits"]`；`POST {api}/v1/images/generations` 收 OpenAI 的请求体，回 OpenAI 的 JSON（`data[].b64_json` 约 1 MB，`usage`，另有 `copilot_usage`）；`"stream":true` 回 400，错误体是 JSON 但 `Content-Type: text/plain`。

- 与其他 POST 端点一样经过 `admit`、并发名额、`readBody`（`COMET_MAX_BODY` 与请求体预算），超限 413。不做标记扫描、附件转换、图片缩放、上下文预检、模型映射。
- 只读 `model`：generations（以及 JSON 形式的 edits）用 `scanTop`；multipart 的 edits 由 `multipartModel` 在已读入内存的字节上手工找分隔符 `\r\n--boundary`，从上一部分的结尾接着找，合计一遍，除 `model` 的值以外不复制；最多看 64 个部分，每个部分的头最多 8 KiB，`model` 的值最多 256 字节，超出或读不懂时返回空，交给 Copilot。分隔符的认法与 `mime/multipart` 相同：`--boundary` 后面是 `--`（结束）或空格、制表符、CR、LF 才算分隔符，此时这一行只能是空格、制表符加 CRLF，否则它会报错，comet 返回空；后面是别的字符（如 `--boundaryX`）是内容，接着往后找；头部空行之后紧跟的分隔符结束一个空的部分；头部里出现分隔符、没有冒号的头部行也返回空。`TestMultipartModelMatchesMime` 在手写的边界情况和 2 万个随机拼出的请求体上与 `mime/multipart` 比对：comet 读出的 model 一定是它读出的那个。不直接用 `mime/multipart`：16 MB 的小部分请求体要 0.9 s CPU 和 455 MB 分配，且不计入请求体预算。请求体原样发往上游，multipart 的 `Content-Type`（含 boundary）原样转发（`reqInfo.ctype`）。
- 模型检查：目录里该模型的掩码不含所请求的图片端点时回 400（同 2.2）；目录里没有的模型 404（`writeModelNotFound`）；没有 `model` 时不拦，交给 Copilot。
- `"stream":true` 照样转发。上游错误体是 JSON 而类型不是 `application/json` 时改标为 `application/json`（`jsonErrorType`，只用于图片端点），OpenAI SDK 才能解析。
- 成功响应走普通的 `serveSuccess` 原样转发，不经 SSE 过滤。401 换 token 重发与其他端点相同；multipart 请求体不进 4xx 采样（`COMET_CAPTURE_DIR`），因为采样文件是 JSON。
- 统计标签 `images`，访问日志的 `ep` 为 `images_generations` 或 `images_edits`。用量只从响应末尾读（`readTail`），`data` 在 `usage` 之后时读不到。
- `/v1/images/variations` Copilot 没有，回 404 `not served by Copilot`。
- 客户端发了 `"stream":true`（JSON 请求体）时访问日志记 `stream=1`。

---

## 3. 上游鉴权

### 3.1 凭据类型

按前缀自动识别，用户不用声明类型。

| 前缀 | 类型 | 用法 |
|---|---|---|
| `gho_`、`ghu_` | OAuth | 先直接用，和 Copilot 自己的 CLI 一样：调 `copilot_internal/user` 确认订阅并取 `endpoints.api`，token 本身当 Bearer。Copilot 回 401 时（`account.reauth`）改为调 `copilot_internal/v2/token` 换短时 Copilot token，并记在账号上（`exchanged`）。换 token 只接受 Copilot 自家 OAuth 应用签发的 token，其他应用的（比如 GitHub CLI 的）回 403，这时退回直接用（实测：`gh` 的 token 换 token 回 403，直接当 Bearer 调 `/models`、`/chat/completions` 都回 200）。`copilot_internal/user` 拒绝时也会试一次换 token |
| `github_pat_` | 细粒度 PAT | 不换 token。调 `copilot_internal/user` 确认订阅并取 `endpoints.api`，之后 PAT 本身当 Bearer |
| 其它 | 不是 GitHub token | 忽略，继续看请求里的下一个值；都不是则按 2.4 回 401 |

### 3.2 类型与签名（`account.go`）

```go
type credKind uint8
const ( credOAuth credKind = iota; credPAT )

type account struct {
    id    string   // sha256(token) 前 8 位十六进制，日志里只出现它
    kind  credKind
    gh    string   // GitHub token，永不写日志

    exch      sync.Mutex                    // 换 token 的单飞锁
    cred      atomic.Pointer[upstreamCred]  // 热路径无锁读取
    exchanged atomic.Bool                   // OAuth token 直接当 Bearer 被 Copilot 拒过，改用换来的短时 token（见 3.1）
    owner     *clientAcct                   // 账号所在的缓存项（见 4.1）；缓存之外建的账号为 nil，没有首次检查

    lastUsed atomic.Int64              // unix 纳秒，缓存淘汰与主动刷新用（见 4.1）
    inflight atomic.Int32              // 在途请求数，大于 0 时不淘汰
}

type upstreamCred struct {
    bearer    string    // Copilot 短时 token，或 PAT 本身
    apiBase   string    // 该账号的 endpoints.api，已去尾斜杠并通过主机校验
    refreshAt time.Time
}

// 返回可用凭据；过期或缺失时在 exch 锁内换新。force 用于上游 401 之后。
func (a *account) credential(ctx context.Context, c *githubClient, force bool) (*upstreamCred, error)

type githubClient struct {
    hc        *http.Client
    shared    *sharedCache  // 实例间共享的凭据缓存（9.10），nil 表示不共享
    apiBase   string        // 默认 https://api.github.com，测试时指向 httptest
    checks    checkSlots    // 首次检查的名额，与 server 的是同一个（见 4.1）
    checkWait time.Duration // 等名额的上限
}
func (c *githubClient) exchangeToken(ctx context.Context, gh string) (tokenResp, error) // v2/token
func (c *githubClient) userInfo(ctx context.Context, gh string) (userResp, error)       // copilot_internal/user

var errCredRejected = errors.New("github credential rejected") // 401/403/404，对客户端回 401（见 2.4）
```

### 3.3 刷新时机

- OAuth：`refreshAt = min(now + refresh_in, expires_at - 5min)`；两个字段都缺失时按 25 分钟。
- PAT：每小时重新调一次 `userInfo`，取 `endpoints.api`。
- 懒刷新是主路径：请求到来时发现过期就在单飞锁内换。
- 主动刷新是补充：`maintain` 每 30 秒扫一遍缓存的账号（见 4.1），只给最近 30 分钟用过且 2 分钟内到期的 OAuth 账号提前换。闲置账号不唤醒，避免无意义的 GitHub 请求。
- 换 token 的请求超时 20 秒，响应体最多读 64KB。先看状态码再解析 JSON，因为错误体可能是纯文本。

### 3.4 `endpoints.api` 的使用与校验

- 每个账号用自己拿到的 `endpoints.api`（个人、Business、Enterprise 的主机不同）。缺失时退回 `https://api.githubcopilot.com`。
- 校验：必须是 `https`，主机必须是 `githubcopilot.com` 或其子域，或 `*.ghe.com`。不通过就用默认值并记日志。这是为了防止一个异常响应把 Bearer 发到任意主机。
- `COMET_API_BASE` 可整体覆盖（测试用），覆盖值不做主机校验。

---

## 4. 客户端账号（`clients.go`）

每个请求只用客户端自己的 token 对应的账号。

### 4.1 token 到账号的缓存

```go
type clientAcct struct {
    a       *account
    cat     catalog      // 该账号自己的模型目录，见 4.2
    catMu   sync.Mutex   // 同一时刻只拉一次目录
    catAt   atomic.Int64 // 上次拉目录的时间，或上次被 GitHub 拒绝的时间
    catGood atomic.Int64 // 上次拉成功的时间
    reject  atomic.Bool  // GitHub 上次被问时拒绝了这个 token
    vouched atomic.Bool  // GitHub 对这个 token 回过 200（拿到凭据，或 /copilot_internal/user）
    userMu  sync.Mutex   // /copilot_internal/user：未验证时同一 token 一次只有一个调用
}
func (ca *clientAcct) verified() bool // (catGood != 0 || vouched) && !reject

type clientAccounts struct {
    mu  sync.Mutex   // 只有改动 m 时才拿（新建、淘汰、sweep）
    m   sync.Map     // token 本身 → *clientAcct
    n   atomic.Int64 // m 的条目数，只在 mu 内改
    buf []evictEnt   // 淘汰用的暂存，复用
}
func (c *clientAccounts) get(token string) *clientAcct   // 不是 GitHub token 时返回 nil
func (s *server) admit(w http.ResponseWriter, r *http.Request, ep endpoint) (*clientAcct, bool) // 失败时已写好 401、503 或 502，返回 nil
```

- 缓存的意义：换来的 Copilot token（单飞交换、按 3.3 刷新）和模型目录在同一 token 的请求之间复用，而不是每个请求都去 GitHub 换一次。
- `admit` 在路由之后、并发检查之前执行：按 2.4 找出 GitHub token，`get` 取出或新建它的 `clientAcct`，更新 `lastUsed`，确保目录已加载（4.2；新 token 的这一步受下面的首次检查上限约束），账号未验证而请求要发往 Copilot 时再确保有凭据（见下面「检查失败后的 30 秒」），然后把账号返回给路由，由路由作为参数交给处理函数（见下面「账号经参数传递」），`reqInfo.acct` 指向它。
- 首次检查的并发上限（另见下面「检查失败后的 30 秒」与「`/copilot_internal/user`」两条）：首次检查指为一个未验证的账号（`clientAcct.verified` 为假，见下面「验证状态」）向 GitHub 发的请求，即取凭据（`credential` 里的 `copilot_internal/user` 与换 token，不论是拉目录、`admit`、处理函数还是别处要的），以及 `serveCopilotUser` 的透传。全进程同时最多 4 个（`firstCheckMax`；`server.checks` 是容量为 4 的 channel（`checkSlots`），`githubClient.checks` 是同一个，每个进程只有一个 `server`）。拿不到名额的请求最多等 5 秒（`firstCheckWait`），客户端断开就不再等；仍拿不到就回 503、`Retry-After: 5`，消息 `server busy, retry later`，按入口协议的形状（`writeError`：OpenAI、Anthropic 的 type 为 `overloaded_error`，Gemini 为 `UNAVAILABLE`；`/copilot_internal/user` 用 OpenAI 形状）。这次请求没有问 GitHub，所以不记 `catAt`，同一 token 的下一个请求重新排队。拒绝时写一行访问日志（`status=503`、`err="first-time token checks busy"`、账号 id）；POST 请求还按端点计入 `requests`（`<端点> 503`），和处理函数自己的拒绝一样。理由：没有上限的话，客户端带着大量编造的 `gho_…`、`ghu_…`、`github_pat_…` 就能让 comet 同时向 GitHub 发同样多的请求，可能让本机被 GitHub 限流，连累真实用户换 token。
- 已验证的账号完全不受影响：`ensureCatalog` 的快路径不碰名额，`credential` 为它们问 GitHub 也不拿名额；后台刷新（`ensureCatalog` 里 `TryLock` 起的 goroutine、`maintain`）在 context 里标了 `inBackground`，也不拿名额（`maintain` 只刷新已经有凭据的账号，即 GitHub 接受过的）。
- 检查失败后的 30 秒：新 token 的第一次检查因 GitHub 5xx、超时或网络错误（不是 401、403、404）失败时，`ensureCatalog` 在 `catalogRetry`（30 秒）内不再拉目录，放请求往下走。这些请求之后取凭据仍要问 GitHub，所以名额由 `credential` 自己拿（`githubClient.firstCheck`）：要问 GitHub 而账号未验证时先拿名额，GitHub 一回答就还（`fetchHeld`）。否则 GitHub 出问题期间，大量编造的 token 每个只占一次名额做检查，之后就能在 `attempt` 里不受限制地换 token。为了让拒绝按入口协议回 503（处理函数里取凭据失败只会回 502），`admit` 对未验证账号、要发往 Copilot 的请求（`sendsUpstream`：所有 POST，除了两个 count_tokens）先取凭据：已有可用凭据时不问 GitHub；否则这一步就是这个请求的首次检查，拒绝时回 503（日志、计数和上面一样），GitHub 拒绝回 401，别的失败回 502（`Copilot request failed: ...`，和 `dispatch` 取凭据失败时一样，记一行访问日志，POST 计入 `<端点> 502`；客户端已断开则记 499），不交给处理函数再问一次。成功后处理函数直接用缓存的凭据。GET `/models` 与两个 count_tokens 不用凭据，直接放行，不问 GitHub。处理函数里仍可能要为未验证账号问 GitHub 的少数情况（凭据恰好在 `admit` 之后到期等）同样要拿名额，最多等 5 秒（从进入 `credential` 算）；拿不到时走 `dispatch` 的取凭据失败路径，回 502 `Copilot request failed: first-time token checks busy`，不是 503。
- 为账号访问 GitHub 的地方只有两处，都已纳入：`githubClient.get`（只由 `credential` → `fetchCredential` 调用：`copilot_internal/user` 与 `copilot_internal/v2/token`；`credential` 的调用方是 `fetchModelRows`（拉目录，含 `/models` 回 401 后的强制重换）、`attempt`（生成、Gemini、联网搜索都经过它，含 Copilot 回 401 后的强制重换）、`admit`、`maintain`），以及 `serveCopilotUser`。发往 Copilot 的请求（`/models`、推理、搜索）不占名额：它们用的是 GitHub 发的凭据，编造的 token 拿不到凭据，到不了这一步。`reauth` 只丢弃凭据，不发请求；`update.go` 查的是 comet 自己的发布，与账号无关。
- 验证状态：`verified() = (catGood != 0 || vouched) && !reject`。`vouched` 表示 GitHub 对这个 token 回过 200：`credential` 拿到了凭据（`copilot_internal/user` 或换 token 成功，或用了别的实例放在共享缓存里的凭据），或 `serveCopilotUser` 透传得到 200。`reject` 表示 GitHub 上次被问时拒绝了它（401、403、404）：`credential` 被拒（不论谁调的）或 `serveCopilotUser` 被拒时置上，同时记 `catAt`，于是 `ensureCatalog` 与 `serveCopilotUser` 的 30 秒退避也适用于这些拒绝；拿到凭据或 200 时清掉；拉目录因别的原因（5xx、超时）失败时不动，因为那不是 GitHub 对 token 的判断：否则 GitHub 出问题时一次后台刷新就让被拒的账号重新算作已验证，它的 GitHub 请求不再拿名额，淘汰时也排到最后。被拒过的 token 在这之后 30 秒内直接回 401，不再问 GitHub。这些都在 `clientAcct.noteVerdict` 里；`account.owner` 指回账号所在的 `clientAcct`，缓存之外建的账号（`owner` 为 nil）没有首次检查。拿到凭据就算验证，因为这和拉成功目录一样是 GitHub 接受了这个 token，编造的 token 拿不到；这样凭据拿到了、`/models` 却失败的新账号，之后 Copilot 回 401 引起的强制重换也不用再拿名额。
- 后来的拒绝会降级：已验证的账号被拒后（目录刷新、`admit` 或处理函数里取凭据、`maintain`、`/copilot_internal/user`），`verified` 为假，淘汰时和未验证的一起先走，再为它问 GitHub 又要拿名额。处理函数里换 token 被拒也立即降级，不等下一次目录刷新。拉成功过目录的账号被拒后仍走 `ensureCatalog` 的快路径，继续用缓存的目录；它的请求要用凭据而凭据已丢弃时，由 `admit` 取凭据，占名额。
- `/copilot_internal/user`：未验证时在 `clientAcct.userMu` 上排队，同一 token 同时只有一个调用问 GitHub，占一个名额；排队的不占名额，排到后再看：30 秒内被拒过就回 401，不问 GitHub；已验证（前一个得到 200）就自己去问，不占名额，调用之间不共用 GitHub 的回答（回答里是实时的额度，每个客户端拿到的都是它自己那次的）；都不是（前一个失败或没等到名额）就自己做检查，最多等到它自己进来后的第 5 秒。GitHub 回 200：置 `vouched`，账号算已验证（不拿名额，淘汰时在已验证的一组），但不假装拉过目录（`catGood` 不变），之后第一次拉目录照常同步进行，只是不拿名额。回 401、403、404：置 `reject` 并记 `catAt`。名额和 `userMu` 在 GitHub 回答、响应体读完后就放掉，然后才把回答写给客户端。这样同一个新 token 的并发调用不会各占一个名额、各问一次 GitHub，只调这个端点的客户端也会被验证，不会每次都占名额、淘汰时先走。
- 锁的顺序：`catMu` → `a.exch` → 名额；`userMu` → 名额。名额总是最后拿，持有名额时只等 GitHub，不等任何锁，所以不会死锁，也没有请求拿着名额等别的请求的锁。同一个新 token 的并发请求在 `catMu`（拉目录）、`a.exch`（取凭据的单飞锁，同一 token 同时只有一次换 token）或 `userMu` 上排队，不占名额；排到时前一个已经结束，直接用它的结果（目录已加载；或凭据已换好，`credential` 发现凭据变了就直接返回；被拒则回 401；30 秒内因别的原因失败过则放行，要用凭据的再自己取），所以检查比 5 秒还慢也不会被拒。只有前一个没等到名额或失败时，下一个排到的请求才自己去等名额，最多等到它自己进来后的第 5 秒，不会叠加：这个截止时间由 `ensureCatalog` 与 `admit` 用 `checkBy` 放进 context 交给 `credential`，等锁的时间算在内，一个请求先拉目录、再取凭据时两处用的都是它到达后的第 5 秒。`catalogWaitMax`（10 秒）从请求进入 `ensureCatalog` 起算，包含等名额的时间；名额最多等 5 秒，所以拉目录至少还剩 5 秒。拉目录里的 `GET {api}/models` 发往 Copilot，不在名额内：这时账号已拿到凭据，已经验证。
- 持有名额期间账号的 `inflight` 加一，检查中的账号不会被淘汰；否则结果留在一个已经离开缓存的账号上，同一 token 的下一个请求还要再查一次。等名额的请求不加：等的请求可能很多，都算在途的话缓存就没有上限了。
- `get` 的顺序：先用 `classifyToken` 查前缀，再不加锁地查 `sync.Map`，只有没命中时才拿 `mu`、在锁内再查一次（同时到来的几个请求只建一个账号），然后 `newAccount` 建账号（含 sha256 派生的短 id）。已缓存的 token 只付一次无锁查找，不分配。`presentedKeys` 小到能内联，候选凭据放在调用方栈帧里的定长数组上（`appendPresentedKeys`，最多 5 个）。`BenchmarkClientLookup` 198 ns / 0 B / 0 allocs（测量条件见 6.7）。
- 前缀不对的值不进缓存，所以随便填的 key 不会占位置。
- 上限 1024 个账号。满了再来新 token 时，淘汰最多四分之一的空闲账号（`inflight` 为 0 的），按 `lastUsed` 从旧到新；在途的账号不淘汰。只在一组里挑：有空闲的未验证账号（GitHub 从没接受过，或之后被拒，即 `clientAcct.verified` 为假，见上面「验证状态」）时只淘汰它们，不够四分之一也不动已验证的；没有空闲的未验证账号时，才按同样的规则淘汰已验证的。这样大量新 token 只会互相挤掉，不会挤掉真实用户空闲的账号。没有采用「两组排在一起取前四分之一」：检查中的未验证账号在途，每轮空闲的未验证账号会比四分之一少几个，差额每轮都从已验证账号里补，持续的洪水会把真实用户一点点挤光。可淘汰的未验证账号只剩几个时，每次淘汰得少，下一次未命中很快又要扫一遍表；这时要淘汰的不到四分之一，不排序，只多一次 `Range`。
- `maintain` 每 30 秒运行一次：丢弃空闲超过 1 小时的账号；对最近 30 分钟用过、2 分钟内到期的 OAuth 账号提前换 Copilot token（见 3.3），同一账号同时只有一个刷新在跑。
- 被淘汰或丢弃的账号再来请求时重新建立，代价是一次换 token 和一次目录拉取。
- 并发：命中不拿锁。`m` 是 `sync.Map`（Go 1.24 起是并发哈希前缀树，`Load` 无锁）；对 `m` 的每次改动（新建、淘汰、`sweep`）都在 `mu` 内，所以 `n` 精确，`list`、`sweep`、淘汰在 `mu` 内 `Range` 看到的是固定的一组条目，`count` 直接读 `n`。淘汰只挡住同时发生的其它未命中，不挡命中；它把空闲账号的 `lastUsed` 读一遍放进复用的暂存切片，用 `slices.SortFunc` 排序后删掉最旧的 n 个，不分配（`clients_ref_test.go` 留着一份拿全局锁的参照实现，`clients_conc_test.go` 用它核对静止缓存上选中的账号相同，`clients_evict_test.go` 在被选中的那一组里对照）。`clients_bench_test.go` 实测（并发 4）：1024 个已缓存 token 的并发命中 `BenchmarkClientGetParallel` 10.2–10.9 ns；每 256 次查找来一个新 token、缓存已满的 `BenchmarkClientGetParallelChurn` 61–100 ns；单线程 `BenchmarkClientLookup` 196–206 ns。其它做法：`sync.RWMutex` 只到 92–110 ns（读者计数所在的缓存行在核间来回），分 16 片的互斥锁 62–69 ns；写时复制的 `atomic.Pointer[map]` 命中最快（8 ns），但每个新 token 都要复制整张表，新 token 占 1/16 时每次查找 3.5–4.2 µs，所以没选。
- 账号经参数传递：`admit` 返回 `(*clientAcct, bool)`，调用处把账号作为参数交给处理函数（`handleGenerate`、`handleGemini`、`serveModels`、`serveModel`、`serveGeminiModels`、`serveAlphaSearch`；两个 count_tokens 只做估算，不用账号）。不放进 context，省掉每个请求的两次分配（`context.WithValue` 与 `r.WithContext` 复制整个 `http.Request`，合计 368 B）。

### 4.2 每个账号的模型目录（`models.go`）

- 每个账号有自己的 `catalog`：不同账号（个人、Business、Enterprise）能用的模型不同，不合并。
- 新 token 的第一个请求同步等待 `GET {api}/models`（带 `OpenAI-Intent: model-access`），最多 10 秒，等首次检查名额的时间也算在内（见 4.1）。拉目录要先取凭据，所以 token 交换也在这一步完成，名额只在问 GitHub 的这段时间里占着；GitHub 拒绝 token 时这里回 401（见 2.4），并丢掉缓存的凭据。只经 `/copilot_internal/user` 验证过的账号，第一次拉目录同样同步进行，但不占名额。
- 拉取因网络等原因失败或超时时请求照常往下走，交给上游判断；30 秒内不再同步重试。账号仍未验证而请求要发往 Copilot 时，`admit` 先取凭据，这是一次首次检查（见 4.1「检查失败后的 30 秒」）。
- 拉成功后每 10 分钟在后台刷新一次（失败后 30 秒再试），请求不等待，继续用旧目录。
- 这里用 `encoding/json` 完整解码：它不在热路径上，响应也小。
- 目录保存端点位掩码（chat、responses、messages、图片生成、图片编辑、embeddings、其他，见 2.2）、`max_prompt_tokens`（供 12.2 的本地预检），以及预先渲染好的 `/v1/models` 响应体（按 id 稳定排序去重，请求时直接写出）。同一个 id 出现多次时取上游列表里的第一行（`sort.SliceStable`）。Gemini 形状的列表在第一次用到时从它生成（见 11.12）。
- 这些内容放在一个不可变的 `catData`（`body`、`masks`、`limits`、`gem`）里，`catalog` 只持有指向它的 `atomic.Pointer`。`internCatalog` 按渲染后响应体的 sha256 在一张弱指针表里查：已有账号用着同样的列表时直接共用那一份，后台刷新拿到相同字节时也继续用原来那份。表里只存 `weak.Pointer`，没有账号再指向的列表被回收后由 `runtime.AddCleanup` 删掉表项，所以被淘汰、丢弃或换了列表的账号不留下任何东西。同一个套餐的账号通常列表相同。
- 实测（99.6 KB、40 个模型的列表，200 个账号）：列表相同时每个账号的堆占用约 0.9 KB；列表各不相同时为 124 KB。`TestCatalogHeapPerAccount` 断言列表相同时每个账号少于 16 KB。`BenchmarkCatalogLookup` 57 ns，0 allocs。
- 目录已加载而其中没有请求的模型时，回 404，形状与各 SDK 的「模型不存在」一致（`writeModelNotFound`）。目录没加载时不拦，交给上游。

### 4.3 会话键

会话键不用于选账号，只用于给 Responses 请求注入 `prompt_cache_key`（见 5.3），以及作为搜索请求的会话（见 12.3）。

会话键的来源，按顺序取第一个有的：
1. 客户端头 `X-Session-Id`。
2. 请求体顶层的 `prompt_cache_key`（Responses）或 `metadata.user_id`（Messages）。
3. 兜底：`fnv64(model + system 或 instructions 的前 2KB 原始字节 + messages 或 input 第一个元素的前 4KB 原始字节)`。

第 3 项直接哈希原始字节，不解码。只取第一个元素是因为它在整段对话中不变，而数组的后续部分每轮都在增长。

### 4.4 上游错误与同账号重试

没有可换的账号，所以也没有冷却。上游错误按入口协议的形状交给客户端（Gemini 入口按 11.10 改写；超长上下文的改写见 12.2），只有下面几种情况在同一账号上重试一次：

| 触发 | 处理 |
|---|---|
| 取凭据时 GitHub 回 401/403/404 | 丢弃缓存的凭据，回客户端 401（见 2.4） |
| 取凭据时网络错误或 5xx | 回 502，文本见 2.5 |
| 推理 401，OAuth 账号 | 丢弃缓存的 Copilot token，强制重换后重试一次；再 401 则把上游 401 交给客户端 |
| 推理 401，PAT 账号 | 丢弃缓存的凭据，把上游 401 交给客户端 |
| 推理 401 且响应体含 `does not belong to this connection` | 不是凭据问题，剥离后重发一次，见 5.4 |
| 400，请求体里有图片 | 清洗图片后重发一次，见 12.6 |
| 402、403、429、5xx | 原样交给客户端（含 `Retry-After` 等限流头），不重试；下一行除外 |
| 502、503、504 且响应体不是 JSON（GitHub 前端的 HTML「Unicorn!」页、`Upstream service temporarily unavailable` 之类的文字，`gatewayFailure`） | 稍等（上游 `Retry-After`，最多 2 秒；没有则 300-600 毫秒，等待期间早提交的保活照发）后同一份字节重发一次，计入 `attempts` 的 `gateway_retry`；这次失败用了 20 秒以上（`gatewayRetryFast`）不重发，其余时限、`/images` 不重发、客户端已断开不重发，同连接断开那一行。联网搜索请求、搜索后的后续请求和流续写请求（都走 `sendSide`）同样处理；续写自己失败后的 1 秒等待不变，两者不叠加在同一次发送上。再失败回原状态码，正文换成固定措辞（`gatewayText`，如 `GitHub Copilot gateway timeout (HTTP 504 from Copilot's frontend), retried once`），按入口协议的错误格式；上游的 `Retry-After`、请求 id 照转；原响应体截断后只进访问日志（`gh_req` 记 `X-Github-Request-Id`）。JSON 错误体是 Copilot 自己的，原样交给客户端 |
| 400 且错误码是 `model_not_supported` | 原样交给客户端 |
| 其它 4xx（400、404、413、422 等） | 请求本身的问题，原样返回客户端，不重试；可选抽样见 12.8 |
| 等响应头时连接断了（`connBroke`：读写错误、EOF、HTTP/2 探活失败） | 同一份字节重发一次，计入 `attempts` 的 `conn_broke`；再断就回 502。两次合计不超过响应头时限，已经等了一半以上时不重发。`/images` 不重发（可能已经生成并计费）；其他请求也可能已经被 Copilot 处理过、重发再计一次费，和客户端收到 502 后自己重试一样 |
| 连不上、首字节超时 | 回 502，文本是固定措辞，不带网络错误原文（2.5） |
| 客户端取消 | 不计失败，日志记 499 |

402 表示月度高级额度用完；允许超额的账号高级额度为负时，高级模型仍回 200，不出现 402。

## 5. 请求流水线

### 5.1 总览（`proxy.go`）

```
客户端请求
  1. 路由、方法检查；admit：取 GitHub token，找到或建立它的账号，新 token 先等目录（首次检查同时最多 4 个，见 4.1、4.2）
  2. 并发与请求体预算检查；把请求体读进池化缓冲
  3. scanRequest：一遍顶层扫描，得到 model、stream、会话键、initiator、vision 和待改写的片段，标记扫描顺带做（6.8）
     附件转换开着时（chat、messages）：标记里有附件才找附件块；转换换掉了请求体，就从扫描前的状态对新字节重做第 3 步
  4. 模型名解析（用该账号的目录）；按端点位掩码校验协议
  5. 有改写时：能就地写就在原缓冲里写（editInPlace），否则 applyEdits 生成新缓冲；没有改写直接用原字节
  6. 目录已加载而其中没有该模型：回 404
  7. 用客户端的账号尝试：取凭据，构造请求头，发往上游，等响应头
       2xx：进入第 8 步
       可在同账号重试的失败（见 4.4）：处理后重发
       其它失败：按入口协议的形状返回
  8. 写响应头，流式拷贝响应体（SSE 带保活和空闲超时）
  9. 写一行访问日志，更新计数
```

```go
type endpoint uint8
const ( epChat endpoint = iota; epResponses; epMessages; epEmbeddings; epCount; epGemini; epGeminiCount; epImages )

type reqInfo struct {
    ep        endpoint
    model     string   // 客户端发来的模型名
    upModel   string   // 发给上游的模型名
    stream    bool
    initiator string   // "user" 或 "agent"
    vision    bool
    sess      uint64
    acct      *clientAcct  // 客户端自己的账号，admit 返回、由路由作为参数交给处理函数
    edits     []edit
}

func (s *server) handleGenerate(w http.ResponseWriter, r *http.Request, ca *clientAcct, ep endpoint)
func (s *server) attempt(ctx context.Context, a *account, ri *reqInfo, bb *bodyBuf, in http.Header, force bool) (*http.Response, context.CancelFunc, error)
```

### 5.2 上游请求头（`headers.go`）

所有账号统一用 Copilot CLI 身份，因为它对 OAuth 和 PAT 两种凭据都有效，只需要一条代码路径。PAT 配 `copilot-developer-cli` 身份调用 `/chat/completions`、`/responses`、`/v1/messages`，JSON 与 SSE 都回 200。

| 头 | 值 |
|---|---|
| `Authorization` | `Bearer <账号凭据>` |
| `Copilot-Integration-Id` | `copilot-developer-cli` |
| `User-Agent` | `copilot/1.0.123 (client/github/cli linux v24.16.0) term/unknown`，版本号自动跟随，见 8.5 |
| `X-GitHub-Api-Version` | `2026-09-21`（与 CLI 1.0.123 发送的相同），自动跟随，见 8.5；与 `User-Agent` 来自同一次原子读取 |
| `X-Request-Id` | 客户端发了就沿用，否则新生成 UUIDv4 |
| `X-Interaction-Id`、`X-Agent-Task-Id` | 客户端发了就沿用，否则等于 `X-Request-Id` |
| `OpenAI-Intent`、`X-Interaction-Type` | 客户端发了就沿用，否则 `conversation-agent` |
| `X-Initiator` | 客户端发了就沿用，否则按 5.3 计算 |
| `Copilot-Vision-Request` | 客户端发了就沿用；否则请求体含图片时为 `true` |
| `Content-Type` | `application/json` |
| `Accept` | 沿用客户端的 |
| `Accept-Encoding` | 固定 `identity`，原因见 6.4 |
| `anthropic-version`、`anthropic-beta` | 仅 `/v1/messages`，沿用客户端的；Copilot 接受原样转发的这两个头（是否拒绝未知的 beta 值没有验证过） |

换 token 与 `userInfo` 请求用 VS Code 身份：`User-Agent: GitHubCopilotChat/0.31.2`、`Editor-Version: vscode/1.104.1`、`Editor-Plugin-Version: copilot-chat/0.31.2`、`X-GitHub-Api-Version: 2025-05-01`。

其它客户端头一律不转发，采用白名单而不是黑名单。版本字符串集中定义为常量，并各有一个环境变量可覆盖，因为它们会过时。

### 5.3 请求体处理（`body.go`、`jsonscan.go`、`markers.go`）

原则：请求体只读入内存一次，不做 `json.Unmarshal`，改写用字节片段拼接。

```go
type span struct{ start, end int }

type edit struct{ span; rep []byte }
type member struct{ key int; value span } // key 是键的开引号位置

// 一遍扫描顶层对象，把所关心的键的位置与值片段写进 out。不分配，不解码字符串内容。
func scanTop(b []byte, out []member, keys ...string) bool

// scanTop 加上：对 walk 选中的键（messages、input），在顶层扫描的同一遍里逐个元素读数组，
// 记下第一个、最后一个元素和元素个数（arrEnds），结果与 arrayEnds 相同。
func scanTopEnds(b []byte, out []member, ends []arrEnds, walk uint64, keys ...string) bool

func skipWS(b []byte, i int) int
func skipString(b []byte, i int) (int, bool)  // 先 8 字节一组找引号（最多 32 字节），找不到再交给 bytes.IndexByte，大段 base64 仍是 memchr 的速度
func skipValue(b []byte, i int) (int, bool)

func scanRequest(b []byte, ri *reqInfo, sessHeader string) error // ri.ep 已由路由填好；sessHeader 是 X-Session-Id
func editInPlace(buf []byte, off int, edits []edit) (start int, ok bool) // inplace.go，见下
func applyEdits(b []byte, edits []edit, dst []byte) []byte // edits 为空时返回 b 本身
```

`scanRequest` 做的事，以及每一项的成本：

| 项目 | 适用端点 | 做法 | 成本 |
|---|---|---|---|
| 读 `model`、`stream` | 全部 | 顶层扫描 | 一遍 O(n) |
| 模型名改写 | 全部 | 名字有变化才生成一条 edit | 一次拼接 |
| 会话键 | 生成类 | 见 4.3 | 哈希最多 6KB |
| `X-Initiator` | 生成类 | 见下 | 消息数组的首尾元素在顶层扫描时顺带记下（`scanTopEnds`）；最后一个元素的成员一遍读出（`fieldsOf`） |
| vision 标记 | 生成类 | 标记扫描找 `"image_url"`、`"input_image"`、`"type":"image"`（见 6.8），在顶层扫描里顺带做（`scanTopMarks`） | 不另走一遍；与另外两个预筛共用。附件预筛的三个不带引号的词只在请求体有文件块标记（`mkFile`）而没有 `.docx"` 时另走一遍（附件转换开着时的 chat、messages，见 6.8） |
| `stop` 字符串改成列表 | chat | 顶层 `stop` 的值以引号开头时包一层方括号 | 一条 edit |
| 去掉无 `tools` 时的 `tool_choice` | chat | 顶层有 `tool_choice` 而没有 `tools` 时删除该键 | 一条 edit |
| 剔除不支持的内容块 | chat | 见下 | 仅在预筛命中时才深入遍历 |
| `input` 字符串改成列表 | embeddings | 上游只收数组形式的 `input`，字符串回裸 400；顶层 `input` 是字符串时包一层方括号 | 一条 edit |
| 注入 `prompt_cache_key` | responses | 客户端没给时在对象开头插入 `"prompt_cache_key":"comet-<会话键十六进制>",` | 一条 edit |

**`X-Initiator` 的判定**（客户端没发该头时）：
- chat：`messages` 最后一个元素的 `role` 不是 `user` 则为 `agent`。
- responses：`input` 是字符串则为 `user`；是数组时，最后一个元素是 `role` 为 `user` 的消息则为 `user`，否则（如 `function_call_output`）为 `agent`。
- messages：最后一个元素是 `user` 且其内容里含 `"type":"tool_result"` 则为 `agent`；最后一个元素不是 `user` 也为 `agent`；其余为 `user`。
- 最后一条是工具结果时发 `agent`，上游正常应答。
- 不提供「强制 agent」的开关，因为那是在规避计费。

**剔除不支持的内容块**（chat 只收 `text` 和 `image_url`）：
- 预筛：查 `"input_audio"`、`"audio_url"`、`"video_url"`、`"type":"file"`，与 vision 标记、附件标记一起在顶层扫描里顺带完成（`scanTopMarks`，6.8）。绝大多数请求不命中。
- 命中才遍历 `messages[].content[]`，删除类型不是 `text` 或 `image_url` 的块；某条消息的内容因此变空时，放一个文本块 `[unsupported content omitted]`。
- `COMET_STRIP_PARTS=0` 可关闭，关闭后由上游返回 400。

**对话数组只读一遍**。`scanTopEnds` 在顶层扫描到 `messages` / `input` 时用 `walkArray` 逐个元素读，同时记下第一个、最后一个元素和个数（`arrEnds`），会话键和 initiator 都用这个结果，不再另走数组；embeddings 的字符串 `input` 也直接用顶层扫描的结果。凡是逐元素读与 `skipValue` 加 `arrayEnds` 可能不一致的地方，退回后者：逐元素读没有停在 `]`、某个元素嵌套到 256 层、某个标量元素里含 `"`、`[` 或 `{`。所以坏输入上的结果也与分开读的相同。initiator 读最后一个元素的 `role` 和 `type` / `content` 用一遍 `fieldsOf`。分开读的参照实现留在 `scanref_test.go`，差分测试在 `scanends_test.go`、`skipstring_test.go`，模糊测试 `FuzzScanRequestEnds`、`FuzzSkipString`。

`skipString` 在找下一个引号时先 8 字节一组地看，看满 32 字节（`swarHop`）还没有才调 `IndexByte`：转义多的字符串里引号很密，每个都进一次 `IndexByte` 太贵。`BenchmarkSkipString`：代码文本 4.66 GB/s，转义过的 JSON 0.85 GB/s，正文和 base64 是 `IndexByte` 的速度。

整遍读请求体的只有 `scanTop`（带上面的逐元素读）一遍，标记扫描（6.8）在这一遍里顺带做（`scanTopMarks`）。附件转换开着（默认）时，chat 与 messages 请求只在请求体里有文件块标记（`mkFile`：`"file_data"` 键，或值可能是 `document` 的 `"type"` 键，也在这一遍里顺带找）而没有 `.docx"` 时，才另走一遍找附件的三个不带引号的词（`attachWords`），所以不带文件的请求只读一遍（6.8）。附件预筛排在 `scanRequest` 之后，读的是这一遍的结果。转换换掉了请求体时，新字节再走一遍 `scanRequest`。

**就地改写**（`inplace.go`）。每个 Claude Code 请求都要改模型名，Responses 请求要注入 `prompt_cache_key`，把整个请求体拷进新缓冲（`applyEdits`）的话，5MB 的请求要多分配并拷贝 5MB。所以 `handleGenerate` 先试 `bodyBuf.editInPlace`：

- 不比原片段长的改写写在片段开头，剩下的字节填空格。每条改写都替换完整的记号（一个值、一个连同逗号的成员，或在成员之间插入），空格落在 JSON 允许空白的位置，结果仍是合法且等价的 JSON。
- 比原片段长的改写（插入 `prompt_cache_key` 成员，给字符串 `stop` 或 embeddings 的 `input` 加方括号）用 `readBody` 在每个请求体前面留出的 64 字节（`bodyHeadroom`，见 6.2）：最后一条变长的改写之前的字节往前挪，之后的字节不动。这些改写都在请求体开头附近，挪动的只是几十个字节。
- 一组改写合计增长不超过 64 字节、合计填充不超过 256 字节（`maxInPlacePad`）时用上面两条补空格就地完成。填充有上限，是为了 `stripChatParts` 删掉一大块内容时不把同样多的空格发给上游。
- 补空格做不到时改用**压实**（`compactInPlace`）：仍在同一个缓冲里从左到右逐条改写，保留的字节往前挪，不补空格，结果与 `applyEdits` 逐字节相同。设 c_k 为前 k 条改写的累计增长（c_0 = 0），g 为其中最大的一个，写入从请求体原起点前 g 字节处开始。这样任何一个保留字节都写在它被读的位置或之前，第 k 条改写写完的位置也不超过还没读的字节的开头，所以写指针始终不超过读指针，没读到的字节不会被覆盖。条件是 g 不超过前面的空位：`readBody` 读进来的请求体有 64 字节；没有空位的请求体（附件转换或翻译后的 Gemini 请求体）要求 g = 0，即每条增长的改写之前已删掉至少同样多的字节。压实后请求体从原起点或更前开始、在缓冲末尾之前结束，缓冲后面空着不用。g 超过空位、改写重叠或越界时缓冲不动，才用 `applyEdits` 拷贝（缓冲取自池）。
- 图片（12.6）缩小或换成文字块后写回请求体也用压实，不先试补空格：这里删掉的通常是整张图，补空格总会超限。
- 效果：模型改名与 `prompt_cache_key` 注入不拷贝，5MB 的 messages 请求处理时分配 5.3 MB（`BenchmarkRenameEdit`）；超过 chat 上限、要裁图的 5MB 请求同样是 5.3 MB（`BenchmarkServeReal` 的 chat_image_last）。
- **请求体不逐字节相同**：补空格时，发往上游的请求体在改过名的模型值、删掉的 `tool_choice` 等位置后面多了空格，例如 `"claude-sonnet-4.5"             ,`。按 JSON 解析与客户端发来的等价，但不逐字节相同；失败请求抽样（12.8）存下的就是这份带空格的请求体。压实的结果与拷贝的逐字节相同。
- 三种办法由 `bodyBuf.apply` 依次尝试。改写成功后 `edits` 按位置排好序，每条的 `rep` 指向实际写下的字节（补空格时含空格），描述的正是新请求体，所以 6.8 的 `marksInEdits` 仍然精确。
- 就地改写会覆盖原来的字节，只能在处理函数是请求体唯一持有者、还没有交出任何 reader、之后也不再用旧字节上算出的片段时做：`handleGenerate` 的改写和写回图片都在 `dispatch` 之前，`ri.modelSpan`、`ri.edits`、`findImages` 的结果此后都不再用。Gemini 的 `msgsEnd`（搜索轮次在这里追加，见 12.3）在图片之后，按它前面的改写一起移动。重试前的改写（剥离旧 reasoning、清洗图片）仍用 `swap` 拷贝，因为之前那次尝试的 reader 可能还在读旧字节（6.2）。

**模型名解析**（`modelid.go`）：

```go
// 顺序：用户别名表，然后 Claude 名规范化。不用 regexp，手写解析。
func (m *modelMap) resolve(client string, has func(string) bool) string // has：目录里有没有这个名字
// claude-haiku-4-5-20251001 -> claude-haiku-4.5；claude-3-5-sonnet -> claude-3.5-sonnet；
// claude-sonnet-4-20250514 -> claude-sonnet-4；末尾的 [1m] 先去掉；变体词（-fast）保留。
func normalizeClaudeID(id string) string
```

规范化后的名字照常采用，只有目录里有原名而没有规范化后的名字时保留原名；目录没加载时直接用规范化后的名字。Copilot 接受规范化后的名字：`claude-haiku-4-5-20251001` 改写为 `claude-haiku-4.5` 后回 200。

### 5.4 Responses 的两个特殊处理

1. **旧 reasoning 被拒**：上游回 401 且响应体含 `does not belong to this connection` 时，不重换 token。把 `input` 里 reasoning 项的 `encrypted_content` 字段删掉，在同一账号上重发一次。再被拒则回客户端 400 并说明原因。`COMET_STRIP_STALE_REASONING=0` 可关闭，关闭后直接回 400。请求不会被预先剥离，正常轮次保留 reasoning 连续性与缓存。
2. **id 固定**：只对 `/v1/responses` 的流生效。Copilot 每个事件都会换一套 id，comet 按下面的规则统一：
   - 按 `output_index` 记住 `response.output_item.added` 里的 item id；added 没带 id 时，comet 生成一个 `oi_<index>_<随机串>`。
   - 后续事件的 `item_id`、`output_item.done` 的 `item.id`，以及 `response.completed` 等终态快照里 `response.output[i].id`，都改写成记住的 id。
   - `response.id` 统一成第一次出现的那个。Copilot 只在 WebSocket 上支持 `previous_response_id`，HTTP 客户端不会拿这个 id 去续接，所以改写不影响续接。
   - compaction 条目在快照里沿用 `output_item.done` 给出的 `encrypted_content`，因为 Copilot 会在快照里重新包装一次。

   不做这些，Codex 会把同一段回答显示两遍，按 id 合并终态快照的客户端（AI SDK、OpenCode）会把每个条目再加一遍。实现为逐行扫描，只处理含 `"output_index"` 或 `"response"` 的行；要改写的行在 pinner 复用的缓冲里拼好，流开始之后改写一行不分配（6.7）。它使这一条路径不是纯零拷贝，所以提供 `COMET_PIN_ITEM_IDS=0` 关闭，默认开启。

### 5.5 响应透传（`stream.go`）

```go
// 把上游响应体拷给客户端。sse 为 true 时每次读到数据就 flush，并启用保活与空闲超时；
// cancel 取消上游请求（空闲超时用）；pin 是可选的流过滤器（Responses 的 id 固定、Gemini 翻译）。
func (s *server) relay(st *streamState, body io.Reader, sse bool, cancel context.CancelFunc, pin streamFilter) error

type streamState struct {
    mu        sync.Mutex  // 保护对 w 的写，保活定时器与拷贝循环共用
    w         http.ResponseWriter
    rc        *http.ResponseController
    boundary  bool        // 已写出的字节是否停在事件边界（以 "\n\n" 结尾）
    lastWrite time.Time   // 上次写给客户端的时间（写返回之后记），保活也算；保活按它计；响应头留着时是留多久的起点（5.6）
    ended     bool        // 流的最后一个事件已写出，之后不再保活
    status    int         // 留着等第一次写一起发的响应状态码，发出后为 0（5.6、5.8）
    broken    bool        // 写客户端失败过，之后不再补错误事件
    lastData  atomic.Int64 // 上次读到上游数据的时间；空闲超时按它计
    idle      atomic.Bool // 因空闲超时取消了上游
    tail      tailWindow  // 流末尾 2 KiB 的滚动窗口，结束后扫一次取 usage 写日志
    written   int64
    ping      []byte      // 保活写的字节，nil 表示 ": ping\n\n"
    end       endWatch    // chat、Responses、messages 的透传流：是否以协议的最后一个事件结束（5.8）
}
// 保活与空闲超时共用的 time.AfterFunc 定时器是 relay 的局部变量，不占常驻 goroutine（5.6）。
```

- 拷贝循环：从池里取一个 32KB 缓冲，`Read`，`Write`，`Flush`，循环。不解析 SSE，不按行缓冲。透传流写出之后由 `endWatch` 看每行的开头（5.8），不改字节。
- 流的结束：chat、Responses、messages 的流没有以协议的最后一个事件结束时（上游 EOF、读错误、空闲超时、什么都没发），客户端收到该协议的错误事件，或者在一个字节都没发时收到真正的 HTTP 错误，见 5.8。
- 每个响应都带 `X-Comet-Version`（构建时的版本号）。
- 响应头：转发 `Content-Type`、`Content-Length`（非流式）、`x-request-id`、`x-github-request-id`、限流相关头；其余丢弃。SSE 时补 `Cache-Control: no-cache` 和 `X-Accel-Buffering: no`。
- 事件边界只看每次写出的数据是否以 `\n\n` 结尾，这是一次两字节比较。
- 每次写之前用 `ResponseController.SetWriteDeadline` 设 60 秒期限，清理读不动的客户端。
- chat 的 Claude 响应修正（`chatfix.go`，客户端要求 `n>1` 时不做）：
  - Copilot 的形状：非流式时每个内容块单独一个 choice（文字一个，每个工具调用各一个），都不带 `index`；流式只有一个 choice，但工具调用的 `index` 按块编号，前面有文字时从 1 开始。
  - 非流式：把整个响应读进内存（上限 32 MiB，超过则原样透传）。如果有多个 choice，就合并成一个：`index` 为 0，文字用空行连接，工具调用依次拼接，有工具调用时 `finish_reason` 取 `tool_calls`，并重算 `Content-Length`。否则 SDK 只读 `choices[0]`，会丢掉工具调用；显示所有 choice 的客户端会把这一轮显示好几遍。
  - 流式：`toolIndexer` 只处理含 `"tool_calls"` 的行，按出现顺序把工具调用的 `index` 重新编成 0、1、2…。否则按 index 收集工具调用的客户端会在数组 0 号位留一个空洞。

### 5.6 保活

- 只在上游响应头到达之后保活：SSE 流停在事件边界、且客户端已有 `COMET_KEEPALIVE`（默认 25 秒）没收到任何字节时，写一条 `: ping\n\n` 注释（Gemini 流写的是别的字节，见 11.9）。
- chat、Responses、messages 的流式响应头不在上游响应头到达时立刻发，而是留着（`streamState.status`）和上游的第一批字节一起发，这样上游一个字节都没发就结束时还能回真正的 HTTP 错误（5.8）。上游迟迟不发时，到点就单独发响应头，代替一次保活。留多久从请求进来算起（客户端从发请求起什么都没收到过）：最多一个保活周期，开着提前提交时也不超过提前提交的时间，即 `min(COMET_KEEPALIVE, COMET_STREAM_EARLY_COMMIT)`，默认 20 秒，这样留着响应头不会比不留、靠提前提交还晚。实现是把 `lastWrite` 往前设：请求开始的时间减去保活周期与上限之差，第一个保活正好在留到的时刻到期，`relay` 不需要另外的逻辑。上游响应头本来就来得比这晚时立刻发。提前提交过（12.7）或保活关闭（`COMET_KEEPALIVE=0`）时不留，立刻发。日志里的 `ttfb_ms` 是上游响应头到达的时间。客户端在响应头还留着时走了，日志记 499，与上游答复之前走的一样（dispatch），不算截断。
- 「没收到字节」按 comet 上次写给客户端的时间算（`lastWrite`，响应头和保活本身都算），不按上游上次来数据的时间算。过滤器会把上游的字节变成什么都不写：Gemini 翻译层丢掉没要求思考时的 `reasoning_text`，工具调用的参数要等闭合才发出（11.8.2），模型用一个工具调用写大文件时参数能流好几分钟。按上游读取计时的话，上游一直在发这些字节，comet 就一个保活都不发，客户端可能几分钟收不到一个字节；前面的代理把 300 秒没有数据的连接切掉，客户端拿到一个没有内容的 200。
- 空闲超时按上游读取计（`lastData`）：上游什么都不发时照样在 `COMET_STREAM_IDLE_TIMEOUT` 后断开。保活不算上游数据，否则保活会把卡死的流无限挂住。
- 过滤器写出流的最后一个事件后（Gemini 的结束块或错误事件，`filterEnd`）不再保活。之后上游再来的字节都被丢弃，按客户端计时的话保活会跟在结束块后面。读循环结束时 `flush` 写出的最后一块同样标记（联网搜索还有下一轮时除外），标记和写在同一把锁下，中间插不进保活。
- 透传（没有过滤器）每读到一块就写一块，两种计时没有差别。chat 与 Responses 的行过滤器只扣住半行，客户端那边仍停在两个事件之间，这时的保活是合法的。
- 「上游响应头到达前先回 200」的提前提交会让真实状态码失效，所以它是可选的；推理模型会压着响应头，默认开启，见 12.7。
- 非流式请求无法保活。README 里建议经过 CDN 的长请求使用流式。
- 实现用一个 `time.AfterFunc` 定时器，同时管保活和空闲超时，所以每条流没有额外的常驻 goroutine。拷贝循环只记时间，不碰定时器。定时器每次触发时：上游安静满空闲超时就取消上游；客户端安静满保活周期且停在事件边界就写保活；还没满就在满的那一刻再触发。第一次触发也按客户端上次收到字节的时间算，这个时间可能早于 `relay` 开始：联网搜索的上一轮，或提前提交（提交之后流自己的响应头被吞掉，客户端最后收到的是 `commitWriter` 的保活，`sentAt`）。写的时间在写返回之后记，客户端停读、一次写卡了很久时，紧接着不会再补一个保活。所以客户端最多等一个保活周期（不在事件边界时等下一个周期），联网搜索的轮次交替和提前提交之后也一样。`relay` 返回时在 `st.mu` 下置 `done`，此后定时器既不写也不再触发。定时器先不设时间建好、存进 `tp` 之后才 `Reset` 到第一次的时间：第一次可能是 0（保活已经该发了），先启动再存的话，回调可能在存之前就跑完，找不到定时器去重新设，这条流之后既没有保活也没有空闲超时。

### 5.7 重试、超时、取消

- 重试只发生在向客户端写出第一个字节之前。响应头一旦写出，错误只能在流里报告（5.8），不再重试。
- 只在客户端自己的账号上重试，每种原因最多一次（OAuth 401 重换 token、旧 reasoning 剥离、图片清洗、连接断了，见 4.4），没有跨账号换号。
- 失败时返回上游响应的状态码和响应体（错误体最多缓存 64KB）；连不上、重发后又断了、首字节超时回 502。
- 请求体的重放：上游请求设置 `GetBody`，这样 HTTP/2 的 GOAWAY 和连接复用失败时 Transport 能自己重发。处理函数的引用留到 `Do` 返回之后，Transport 拿了却没用上的重放在这次尝试结束时关掉，见 6.2。

| 超时 | 默认 | 说明 |
|---|---|---|
| 读客户端请求头 | 10 秒 | `ReadHeaderTimeout` |
| 读客户端请求体 | 60 秒 | `SetReadDeadline` |
| 等上游响应头，流式 | 10 分钟 | 超时回 502，取值理由见 12.7 |
| 等上游响应头，非流式 | 15 分钟 | 非流式的响应头要等模型全部生成完 |
| 流空闲 | 5 分钟 | 上游无数据则断开，防止保活把卡死的流无限挂住 |
| 客户端写 | 60 秒每次 | 见 5.5 |
| 优雅退出 | 60 秒 | 之后强制关闭 |

取消：上游请求的 context 派生自客户端请求的 context，客户端断开即取消上游。客户端取消不计失败，日志里记状态 499。

### 5.8 流的结束

透传流（chat、Responses、messages）结束时，客户端要分得清是答完了还是失败了。上游自己不保证这一点，照搬上游的结尾会出现：

- 上游回了 200 和流的响应头，然后什么都不发、或者只发注释就关掉：客户端收到 `200 text/event-stream` 加 EOF，很多 SDK 当成内容为空的成功。
- 流中途上游 EOF、读出错（连接被重置）或空闲超时：客户端收到半个回答和一个正常的结尾。不要求结束事件的 SDK 把它当完整回答，agent 循环拿着半个工具调用继续。

三种协议在这些情况下（马上关、只有注释、几个 delta 后 EOF、几个 delta 后连接重置、几个 delta 后空闲超时），不论开不开提前提交，原样透传得到的都是 200 加干净的 EOF，没有一个错误事件。Gemini 流的这种结尾由翻译器处理（11.8.2、11.9）。

comet 的保证：

- **正常结束不动**：流以协议的最后一个事件结束时，客户端收到的字节与上游的相同。最后一个事件：chat 是 `data: [DONE]`（openai-python 认以 `[DONE]` 开头的任何 data，这里也一样），或者一个非 null 的 `finish_reason`（之后可能只差 usage 块和 `[DONE]`）；Responses 是 `response.completed`、`response.failed`、`response.incomplete`；messages 是 `message_stop`。上游自己的错误事件也算，三种协议都认常见的几种写法（`event: error`；data 以 `{"type":"error"` 或不为 null 的 `{"error":` 开头；最后一个 data 行顶层有不为 null 的 `error`）：客户端已经看到失败了，不再补第二个。
- **异常结束补错误事件**：没有等到这个事件流就结束了（上游 EOF、读错误、空闲超时、一个字节都没有），comet 在末尾补一个该协议自己的错误事件，写法与提前提交之后的错误相同（`streamError`，12.7）：chat `data: {"error":{"message":…,"type":"api_error","code":"502"}}`；messages `event: error` 加 `{"type":"error","error":{"type":"api_error","message":…}}`；Responses `event: response.failed`（`status` 为 `failed`，`error.code` 是状态码）。空闲超时用 504，其余 502。消息是固定的 `upstream stream ended early (<原因>)`，原因是 `eof`（上游正常关闭）、`reset`（读错误：连接或流被重置、响应体被截断）、`idle timeout`、`no events`（一个 data 行都没写出去，原因不论）；不带读错误本身，Go 的读错误里可能有 comet 自己的地址。访问日志的 `err` 仍记原始的错误。Responses 的 `response.failed` 用流里已有的 response id（`idPinner` 记下的第一个，客户端看到的也是它）：openai-python 3.66 与 openai-node 的 `.stream()` 在 id 变了时报 `Lifecycle response identity changed.`，真正的原因就看不到了。没有 pinner（`COMET_PIN_ITEM_IDS=0`）或一个 response id 都还没见过时用 `resp_<request id>`；`sequence_number` 是 0。不补 `[DONE]` 或 `message_stop`：那等于告诉客户端答完了。
- **一个字节都还没发时回 HTTP 错误**：响应头留着等上游的第一批字节（5.6），所以上游一个字节都没发就结束、又没有提前提交时，客户端收到的是真正的 502 或 504，响应体是协议自己的错误形状（`writeError`），SDK 会照常重试。提前提交之后，或者响应头已经代替保活发出去之后，就只能走上一条。
- 客户端已经走了（写失败过，或者上游读取因客户端断开而取消）时什么都不写，也不算截断；响应头还留着时日志记 499（5.6）。
- 判成截断的流计入 `/stats` 的 `stream_cuts`（键是 `端点 原因`，如 `chat eof`）和 `/metrics` 的 `comet_stream_cuts_total{endpoint,reason}`，访问日志行带 `cut=`，原因是 `eof`、`reset`、`idle`、`no_events`。认不出的正常结尾会被当成截断、补一个错误：`type` 在对象中间且最后一个事件超过 2 KiB、chat 在 `finish_reason` 之后又有超过 2 KiB 才结束、下面认的写法以外的上游错误。按 12.8，Copilot 的 JSON 键按字母序排，这些都不是它的写法，但这一点没有线上日志证实；正常结束被误判时会落在 `cut=eof` 的行里（正常的流都以上游正常关闭结束）。
- Gemini 入口不走这里，它的翻译器在 `flush` 里自己补错误（11.8.2、11.10）。

错误事件前面补什么，看客户端停在哪（`endWatch.sep`）：停在事件边界，什么都不补；最后一行是完整的 data 行、事件还没结束，补一个 `\n` 把这个事件结束掉；只有 `event:` 这类字段行时最多补一个 `\n`，错误事件自己的 `event:` 行会覆盖前面的事件名。

断在 data 行中间时，chat 与 Responses 的半行还在行过滤器里（`toolIndexer`、`idPinner` 只放完整的行）。带上它流也结束不了时就丢掉它（`streamState.endsWith`，按写出它之后会怎样判断）：客户端只看到完整的事件和随后的错误事件，SDK 报的是这个错误，而不是先在半行上解析失败（Python 的 `JSONDecodeError`，Node 的 `malformed server-sent event JSON`）。带上它流就完整时（例如最后一行只差换行）照常写出。messages 没有过滤器，半行早已写出，收不回来：补 `\n\n` 把残缺的事件送完，错误事件自成一个事件，客户端可能先在残缺的事件上出错。这是剩下的限制。

怎么认最后一个事件（`endWatch`，`stream.go`）：

- 看 `relay` 写给客户端的字节（经过行过滤器之后），逐行只看开头最多 40 字节：`event:` 行的名字要完全相等；`data:` 的值看开头：`{"type":` 之后（冒号前后可有空格，Python 的 `json.dumps` 写的是 `{"type": "…"`）紧跟一个结束事件的类型和它的右引号（`{"type":"message_stop"` 这一类，`error` 三种协议都算）；`{"error":` 之后不是 `null`；chat 另有 `[DONE]`。不解析 JSON，不缓冲：跨读取的行只把开头那几十字节留在 `streamState` 的定长数组里。一个事件的空行写出去之后它才算结束；看到结束之后就不再看。
- 逐行没看到时，在流结束时读一次 2 KiB 尾窗口，与 `readTail` 一样（12.8）：Copilot 的 JSON 键按字母序排，`"type"` 在 data 的最后，没有 `event:` 行的流从行首看不到它，尾窗口里最后一个 `"type"` 的值是结束事件就算；chat 有非 null 的 `finish_reason` 就算。最后一个事件只差结尾空行也算。最后一个 data 行整行都在窗口里、是完整的 JSON 时，再按顶层成员读一次（`scanTop`）：顶层 `type` 是结束事件，或顶层 `error` 不为 null，都算。这一条接住 `type` 在对象中间、后面还有嵌套 `type` 的事件（最后一个 `"type"` 是嵌套的那个），以及 `error` 不在最前面的上游错误。
- 宁可放过：两种错的代价不一样。把截断认成完整，只是和原样透传一样；把完整认成截断，会在答完的回答后面补一个错误。所以两种键序都认，上游自己的错误事件也认。
- 成本：每行一次 `IndexByte` 加几次短比较（紧跟在一行之后的空行不再找），没有分配。`BenchmarkRelaySSE`（6.7）每个 200 字节的块：透传与 chat 多 75 ns 左右（6%–7%），responses 在噪声范围内，都是 0 allocs。

---

## 6. 性能设计

### 6.1 内存预算（目标机器 512MB）

| 项目 | 估算 |
|---|---|
| 运行时与空闲状态 | 小于 15MB RSS |
| 每条在途流 | 约 60KB：32KB 拷贝缓冲、2KB 尾窗口、几个 goroutine 的栈 |
| 200 条并发流 | 约 12MB，加运行时后小于 60MB |
| 在途请求体 | 由预算上限控制，默认 128MB |
| 上游 HTTP/2 接收缓冲 | 每流上限 1MB，仅在客户端读得慢时才真正占用 |

部署建议 `GOMEMLIMIT=384MiB`。Go 运行时原生识别这个环境变量，comet 自己不写内存限制逻辑。

### 6.2 请求体缓冲与预算（`bufpool.go`）

请求体必须完整缓冲，因为同账号重试（重换 token、剥离 reasoning、清洗图片）要重放，字节级扫描也需要连续内存。成本靠三件事控制：

1. **单个上限**：`COMET_MAX_BODY`，默认 16MiB，超过回 413。有 `Content-Length` 时在读之前就拒绝。
2. **总量预算**：`COMET_BODY_BUDGET`，默认 128MiB。读请求体前按 `Content-Length` 申请额度，申请不到则等待最多 5 秒，然后回 503。没有 `Content-Length` 的请求（分块上传）先申请 16 KiB，缓冲区每次扩容时再补申请增量，读完后归还差额；不一次申请单个上限，否则 8 个卡住的分块上传就能占满默认预算。读请求体时有 30 秒无进展超时（每读到数据就顺延），慢但在动的上传不受影响。Gemini 入口要多留一份翻译后的副本：有 `Content-Length` 时在读请求体之前一起申请，避免持有一份额度再等另一份。`fileData` 下载的内容也计入预算。这是防止少量大图请求把小内存机器撑爆的唯一手段。
3. **尽早释放**：请求体缓冲用引用计数。处理函数持有一个引用，直到确定不再重发（收到 2xx 响应头，或处理函数结束）；交给 Transport 的每个 body reader（请求自己的，和每次 `GetBody` 重放的）各持一个引用，读出最后一个字节或被 `Close` 时放掉，以先到者为准。计数归零就归还缓冲和额度，并清掉 `b`、`whole`、`bufs`：延迟执行的闭包和请求的 `GetBody` 在整条流期间都还引用着 `bodyBuf`，字节不能跟着它活下去。这样一条持续几分钟的流不会一直占着它的请求体。

   reader 不能只在 `Close` 时放掉引用：Go 的 HTTP/2 Transport 要等响应流结束才关请求体（HTTP/1.1 写完就关），上游是 HTTP/2（Copilot 就是）时，每条流都会把整个请求体和它的额度占到流结束，预算被已经在回答的流占满之后，新请求等 5 秒拿到 503。`h2body_test.go` 验证：12 条打开着、还在回答的流（3 MiB 或 512 KiB 的请求体，HTTP/2 与 HTTP/1.1，含 Gemini 入口）占用的预算为 0，每条流留下的堆 0.09–0.19 MiB。

   例外是有意的：开着 `COMET_WEB_SEARCH` 时，带搜索工具的 Gemini 请求在每一轮的流期间都留着它的请求体，因为下一轮的请求体要从这些字节拼出来（`nextRoundBody`，12.3）。

   重发要求字节在可能重发的整段时间里都在。Transport 只在 `Do` 返回之前用 `GetBody` 要新的 reader（HTTP/2 收到 GOAWAY 或 REFUSED_STREAM、复用的连接已经断了、307/308）；同账号重试（重换 token、剥离 reasoning、清洗图片、连接断了，4.4）也都在 `Do` 返回之后、处理函数放掉引用之前。所以某个 reader 读完放掉自己的引用时，处理函数的引用还在，重放拿到的是同样的字节。`reader()` 在计数已经归零时返回错误而不是把它加回 1，最后一个引用没了就再也拿不到 reader。Transport 可能在另一个 goroutine 里关掉正在读的 reader（HTTP/2 会），读和关用一把锁串起来；关掉之后再读返回错误，不会读到已经还给池的缓冲。

   被丢下的重放：HTTP/2 Transport 从 `GetBody` 拿到 reader 之后，如果没有连接可用（GOAWAY 让唯一的连接作废，net/http 会再要一个 reader 去拨新连接），或者在退避等待时请求的 context 结束，就把这个 reader 扔掉，既不读也不 `Close`。它的引用若不放，那份请求体的额度就永远丢掉，每次 GOAWAY 撞上在途请求都会漏一份。所以一次尝试交出去的 reader 都记在 `sends` 里，`Do` 返回后，除了被应答的那个请求的 reader（最后交出去的那个，Transport 可能还在发它），其余全部关掉；`Do` 出错时全部关掉。

额度始终跟着实际要发出的那份请求体走：

- 主路径上改写需要拷贝时（5.3 的就地改写做不到时），`bodyBuf.replace` 立即归还原来的缓冲，额度调整为新请求体的长度。此时还没有任何 reader，旧字节也不再被引用。
- 就地改写让请求体在前面变长时（`extendFront`），多出的字节（最多 64）不等待地记入预算。
- 就地压实（`bodyBuf.compact`，5.3）后请求体仍在原来的缓冲里，只是变短：`b`、`whole`、`room` 指向新的位置（没有空位的请求体只截短 `b`），`bufs` 仍是整块缓冲，按容量归还到它的分级；额度按新旧长度之差调整，变短就立即归还差额，在前面变长的部分（最多 64 字节）不等待地记入。
- 重试前生成的新请求体（`stripEncryptedReasoning` 剥离旧 reasoning、`cleanImages` 清洗图片）用 `bodyBuf.swap`：新建一个 `bodyBuf` 持有新字节，不等待地按其长度记入同一预算，并放掉处理函数对旧 `bodyBuf` 的引用。旧的那份连同它的缓冲和额度一直活到之前各次尝试的 reader 都读完或被 `Close` 为止，因为 HTTP/2 可能在请求体发完之前就回了响应，Transport 还在读它。
- 搜索循环每一轮的请求体（`search.go` 的 `nextRoundBody`）和普通请求体一样计入预算：拷贝之前先按新请求体的长度申请额度，等待最多 5 秒；拿到之后才放掉处理函数对上一轮 `bodyBuf` 的引用。新请求体是从上一轮的字节拷出来的，上一轮的 reader 也可能还没被 Transport 关掉，所以不能把上一轮的额度直接转给新的一轮（只申请差额），等待期间两份额度都占着。申请不到时按普通请求的方式拒绝（见 12.3）。
- 搜索请求本身（`webSearch`，几百字节加提示词）用 `sideBody`，和 `swap` 一样不等待地记入预算，不给搜索增加新的失败方式。

```go
type bodyBuf struct {
    b     []byte // 请求体；可能从缓冲中间开始
    whole []byte // readBody 读进来的整个缓冲（前 room 字节是空位）；没有时为 nil
    room  int    // b == whole[room:room+len(b)]
    bufs  [][]byte // 要归还池的整块缓冲（按整块的容量找分级）
    refs  atomic.Int32
    cost  int64 // 占用的预算额度
}
func readBody(ctx context.Context, r io.Reader, contentLength, max int64, bud *budget, wait time.Duration) (*bodyBuf, error)
func (b *bodyBuf) retain()                  // 调用者自己已经持有一个引用
func (b *bodyBuf) tryRetain() bool          // 计数已归零时不加，返回 false
func (b *bodyBuf) release()                 // 归零时归还池与预算，清掉切片
func (b *bodyBuf) reader() (*bodyReader, error) // 读出最后一个字节或 Close 时 release；计数已归零时返回错误
func (s *sends) next() (io.ReadCloser, error)   // 一次尝试的 Body 与 GetBody
func (s *sends) done(live bool)             // Do 返回后关掉被丢下的 reader
func (b *bodyBuf) replace(out []byte)       // 换成 out，立即归还原缓冲，额度改为 len(out)
func (b *bodyBuf) apply(edits []edit, pad bool) // 就地改写（补空格、压实），做不到时拷贝后 replace
func (b *bodyBuf) swap(nb []byte) *bodyBuf  // 重试用：新 bodyBuf 持有 nb，旧的等 reader 读完或关掉再释放
```

`readBody` 把请求体读到缓冲的第 64 字节处（`bodyHeadroom`），前面留给就地改写（5.3）。预算只按请求体本身的字节计，不计这 64 字节。

缓冲池按大小分级：16KB、64KB、256KB、1MB 各一个 `sync.Pool`。大于 1MB 的直接分配，用完不入池，避免池里长期滞留大块内存。因为多了 64 字节的空位，比某一级小不到 64 字节的请求体要用上一级的缓冲，1MiB−64 到 1MiB 之间的请求体不入池。

### 6.3 上游 Transport

所有账号共用 `COMET_UPSTREAM_CONNS`（默认 4）个 `http.Transport`（`upconns.go`），HTTP/2 连接可以跨账号复用（鉴权在每个请求的头里）。一个 Transport 在到达对端的流数上限之前把同一主机的请求都放在一条 HTTP/2 连接上，连接一断，上面的请求一起失败（线上一次 47～78 个）；分到几个 Transport，断一条只影响一部分。每个请求给在途最少的那个，一样多时给排在前面的，所以一次只有一个请求时始终用同一条热连接。在途算到响应体关闭为止。设为 `1` 就是单个 Transport。每个 Transport 的设置：

| 字段 | 值 | 原因 |
|---|---|---|
| `ForceAttemptHTTP2` | `true` | 一条连接承载多条流，省握手和内存 |
| `MaxIdleConnsPerHost` | 8 | HTTP/2 下实际只用到一两条 |
| `IdleConnTimeout` | 90 秒 | 保持长连接，避免跨洋 TLS 握手 |
| `TLSHandshakeTimeout` | 10 秒 | |
| `ResponseHeaderTimeout` | 不设 | 由每请求的定时器控制，流式与非流式不同 |
| `DisableCompression` | `true` | 见 6.4 |
| `Proxy` | `http.ProxyFromEnvironment` | 免费支持 `HTTPS_PROXY` |
| `HTTP2.SendPingTimeout` | 30 秒 | 空闲连接发 PING 探活 |
| `HTTP2.PingTimeout` | 15 秒 | 探活失败就关连接，避免请求挂在死连接上 |
| `HTTP2.MaxReceiveBufferPerStream` | 1MiB | 限制慢客户端造成的积压 |

`Transport.HTTP2` 字段需要 Go 1.24 及以上，`go.mod` 写 `go 1.25`。这样不需要 `golang.org/x/net/http2`。

换 token 用另一个小 `http.Client`（同一组 Transport，整体超时 20 秒）。

### 6.4 不做压缩

上游请求固定 `Accept-Encoding: identity`，对客户端也不压缩。理由：
- SSE 保活要往流里插字节，压缩流插不了。
- 单核机器上 gzip 是最大的 CPU 开销来源。
- 公网部署前面总有一层 TLS 终结或 CDN，压缩交给它。

### 6.5 服务端

- `net/http` 自带的 `http.Server`，`MaxHeaderBytes` 64KB，`IdleTimeout` 120 秒，不设 `WriteTimeout`（流式响应由每次写的期限控制）。
- 同时支持 HTTP/1.1 和明文 HTTP/2（`Server.Protocols` 打开 `UnencryptedHTTP2`），前置代理用 h2c 回源时一条连接即可承载全部流。
- 两道并发上限，由 `server.enter` 依次检查，`leave` 在处理函数返回时（流结束、出错、客户端取消、panic）归还：
  - **每账号**：`COMET_ACCOUNT_CONCURRENCY`，默认 `0`（不限制；v0.9.0 默认 128，但前面是网关时一个 token 就是所有人，会误伤）。一个账号（一个客户端 token）在途的请求数记在 `clientAcct.active` 上，超过就回 429（形状见 2.5），不占全局名额。它保证一个客户端占不满全局名额，别人不至于全拿 503。两个实例各数各的。请求体预算（6.2）仍是全局的。
  - **全局**：`COMET_MAX_CONCURRENCY`，默认 512，用带缓冲的 channel 实现（`s.sem`）；超过立即回 503，带 `Retry-After: 1`，消息 `too many concurrent requests`。这个 503 不写访问日志，也不计数。
  - 两者覆盖同一批请求，即全部 POST 端点：chat、responses（含 compact）、messages、两个 count_tokens、embeddings、图片端点、Gemini 的 `generateContent`、`streamGenerateContent`、`countTokens`，以及 `/v1/alpha/search`（见 12.3）；拿到名额的请求计入 `stats.inflight`。GET 端点（模型列表、`/copilot_internal/user`、`/healthz`、`/stats`、`/metrics`）不占名额。名额在 `admit` 之后才拿，新 token 的首次检查另有上限（见 4.1）。`s.sem` 只在 `enter` 和 `leave` 里出现（`TestSemOnlyInEnter`），所以不会有端点占了全局名额却没记到账号上。
  - 放行的请求在这里不加锁、不分配：一次原子加、一次读、一次比较。被拒的请求在减回去之前短暂计入 `active`，所以瞬时可能读到 N+1，放行的不会超过 N。
  - `active` 覆盖请求的整个生命期，比 `account.inflight` 宽：后者只覆盖等上游和转发应答的那段（以及首次检查），不含读入和处理请求体。淘汰和清扫因此也看 `active`：有请求在途的账号留在缓存里，否则同一个 token 的下一个请求会新建一个账号，一个 token 就有了两个计数。`admit` 找到账号与 `hold` 记数之间的空隙用 `dropped` 标记关上：`dropLocked` 先置标记再读 `active`，不为 0 就撤销并留下账号；`hold` 先加 `active` 再读标记，读到就退回、等淘汰结束，改记到这个 token 现在缓存的账号上（所以 `enter` 返回的账号可能不是 `admit` 给的那个）。两边的写和读是顺序一致的，要么淘汰看到请求，要么请求看到标记。
- 路由用一个 `switch` 匹配路径，不用 `ServeMux` 的模式匹配，热路径上少一次分配。

### 6.6 热路径上不分配的地方

- 取账号：在请求头里找 GitHub token（候选凭据在栈上的定长数组里），查一次 `clientAccounts` 的 map；只有新 token 才建账号（4.1）。查模型目录是一次 map 查找（`BenchmarkCatalogLookup`，0 allocs）。
- 扫描：`scanTop` 返回定长数组，不建 map。
- 改写：放得下时在原缓冲里就地写，不拷贝请求体（5.3）。
- 计数：`estimateGeminiTokens` 不随键的个数分配（11.12）。
- 请求头：上游请求的 `http.Header` 预先按容量分配；静态头的值是常量切片，直接赋值而不调用 `Set`。
- 访问日志：手写 logfmt，追加到池化的 `[]byte`，一次 `Write`。不用 `log/slog`，因为它每条记录都有分配。
- 请求 id：`crypto/rand` 读 16 字节，手写十六进制编码到栈上数组。

### 6.7 基准测试（`bench_test.go`）

本节和 6.8 的实测数字，测量条件都是：Go 1.27，linux/arm64，`GOMAXPROCS=4`，共享机器（有噪声，两次相差超过约 10% 的给出范围；多次交替运行的取最小值）。

| 基准 | 断言目标 | 实测 |
|---|---|---|
| `BenchmarkScanRequest`，分 1KB、100KB、5MB（含 base64 图片）三档 | 0 allocs/op；5MB 档以 GB/s 计 | 1KB 1.23 µs；100KB 4.6 µs；5MB 177–183 µs（约 29 GB/s，请求体几乎全是一个长字符串，是最好情况）；实测 1 alloc/op（24 B，与请求体大小无关），没有达到 0 |
| `BenchmarkApplyEdits` | 1 alloc/op（目标缓冲来自池时为 0） | 2.7 µs / 24 B / 1 alloc。这 1 次是基准自己把 `rep` 转成 `[]byte`，`applyEdits` 本身不分配 |
| `BenchmarkNormalizeClaudeID` | 0 allocs/op | |
| `BenchmarkClientLookup`（从请求头取 token 并查缓存） | 记录 allocs/op | 198 ns / 0 B / 0 allocs |
| `BenchmarkCatalogLookup`（`catalog_mem_test.go`，查账号目录） | 记录 allocs/op | 57 ns，0 allocs |
| `BenchmarkRelaySSE`（`relay_bench_test.go`，真实的 `relay`，`io.Pipe` 每次 `Read` 给出一个 200 字节的 SSE 事件，保活与空闲定时器按默认配置开着，一次 `relay` 跑完全部 b.N 块，所以每 op 就是每块） | 透传与 chat 每块 0 allocs | 透传（无过滤器）约 1.18 µs，0 allocs；chat（`toolIndexer`，文本 delta）约 1.43 µs，0 allocs；responses（`idPinner`，每行的 `item_id` 都要改写）2.06–2.11 µs，0 allocs，见下。三档都含流结束的识别（`endWatch`，5.8），按各自的协议看结束（透传档的事件是 messages 的形状）；它在透传与 chat 档约占 6%–7%（chat 是每个 data 行对 `{"type":` 与 `{"error":` 的检查），responses 档在噪声范围内 |
| `BenchmarkProxyEndToEnd`（httptest 假上游，每个核 16 个请求同时进行，4 核时为 64） | 记录 B/op 与 allocs/op，作为回归基线 | |
| `BenchmarkScanRequestReal`（`markers_bench_test.go`，5MB，标记不出现或只在最后一条消息里：纯文本 chat、带工具历史的 chat、messages、responses） | 0 次与请求体大小有关的分配；`BenchmarkScanRequest` 的请求体里标记在最前面，看不出预筛的成本 | 纯文本 chat 约 0.69 ms；带工具历史的 chat 约 2.52 ms；最后一条带图片的 chat 约 0.70 ms；messages 约 2.86 ms；responses 约 2.22 ms（机器负载高时的最小值）。这个基准只要图片组；`.docx"` 的检查让它慢 0.6%–2.8%（0.01–0.07 ms），`marksAt` 对 `"type"` 的判断在噪声范围内 |
| `BenchmarkScanRequestParts`（`scanparts_bench_test.go`，5MB，同上的请求体：`top` 是 `scanTopEnds` 单独，`marks` 是 `scanMarks` 单独，`both` 是 `scanTopMarks`） | `both` 与 `top` 之差是标记的成本，`both` 应明显少于 `top` 加 `marks` | `marks` 比 `top` 略多（纯文本 chat 0.73 对 0.56–0.60 ms，其余 2.6–2.9 对 1.9–2.2 ms，见 6.8）；`both` 比 `top` 多 0.1–0.7 ms（messages 最多） |
| `BenchmarkScanRequestAttach`（`prepare_bench_test.go`，5MB，chat 与 messages，带代理实际要的组：chat 要不支持的内容块、附件和文件块，messages 要附件和文件块） | `new`（`scanRequest` 一遍回答附件预筛，没有文件块标记时不走附件词那一遍）比 `words`（不要 `mkFile`，附件词另走一遍）和 `prev`（预筛先单独扫，再 `scanRequest`）快 | `new`：纯文本 chat 0.69 ms；带工具历史的 chat 2.69 ms；最后一条带图片的 chat 0.67 ms；messages 2.92 ms；都是 1 次分配，与请求体大小无关。`words` 依次是 2.18、3.91、2.18、4.41 ms；`prev` 是 2.85、6.04、2.79、6.37 ms。`new` 与 `BenchmarkScanRequestReal`（只要图片组）只差 0.02–0.17 ms（`.docx"` 在字符串两端的检查，chat 还有不支持的内容块要核对的 `"type"`） |
| `BenchmarkPrepareReal`（`prepare_bench_test.go`，5MB，`prepareGenerate` 对 `prevPrepareGenerate`：发往上游之前的全部工作，含读入缓冲，默认配置） | 同上 | `new`：纯文本 chat 1.57 ms；带工具历史的 chat 3.51 ms；最后一条带图片的 chat 3.20 ms；messages 3.62 ms；responses 约 3.1 ms。`prev`：3.95、7.00、5.52、7.16 ms，responses 5.35 ms（responses 的 `prev` 用的是标记扫描单独一遍的 `scanRequest`）。两者分配相同（5.25 MB，10–41 次） |
| `BenchmarkServeReal`（同样的请求体加 Gemini，2KB、100KB、5MB 三档，走真实的 `ServeHTTP`） | 请求进来到发往上游的全部成本，作为回归基线 | 5MB：纯文本 chat 5.03 ms；带工具历史的 chat 6.95 ms；最后一条带图片的 chat（超过 chat 上限，要裁图，裁图后就地压实）6.47 ms；messages 7.10 ms；responses 约 6.4 ms；以上分配都是 5.3 MB（约 200 次），注入 `prompt_cache_key` 与裁图都不拷贝请求体；Gemini 19–20 ms / 34.7k allocs / 17.19 MB。100KB Gemini 0.72–0.74 ms / 915 allocs |
| `BenchmarkRenameEdit`（`inplace_bench_test.go`，5MB 的 Claude Code 形状 messages 请求，带日期的模型名要改名、短名不用改） | 两者之差是改写的成本 | 改名的请求处理时分配 5.3 MB，与不改名的相同 |
| `BenchmarkSkipString`（`skipstring_test.go`，按文本类型） | 记录 GB/s | 代码 4.66 GB/s；转义过的 JSON 0.85 GB/s |
| `BenchmarkEstimateGeminiTokens`（`count_bench_test.go`） | 记录 allocs/op | 59–67 µs / 0 allocs |
| `BenchmarkMarkerGates`，分 `old`（被 `scanMarks` 取代的三个预筛，作为参照留在 `markers_test.go` 里）与 `new`（`scanMarks` 一遍） | `new` 在真实形状的请求体上快 4 到 50 倍（见 6.8） | |

图片与附件的基准（`BenchmarkFitImagesMessages50`、`BenchmarkConvertAttachmentsRepeatedDocx`、`BenchmarkAttachmentTextRepeatedDocx`）见 12.5、12.6，Gemini 的见 11.15。

`BenchmarkRelaySSE` 的 responses 档改写每一行都不分配：事件类型用 `strEquals` 直接比较，不转成 `string`；每个固定的 id 在记下时就用 `quoteJSON` 编码好一次，和 id 存在一起；改写后的 JSON 和整行写进 pinner 自己复用的两个缓冲；`applyEdits` 只有一条改写时不排序，多条时用 `slices.SortFunc`，不分配。返回的行只保证活到下一次调用，`lineFilter.feed` 拿到后立即追加进输出，没有别的调用方。`toolIndexer` 改写工具调用编号时也一样。只有开着 `COMET_PIN_ITEM_IDS`（默认开）的 Responses 流才走这条路径，5.4 已说明它不是零拷贝：改写的行仍要复制一遍。参照实现留在 `streamref_test.go`，`streamequiv_test.go` 和 `chatfix_equiv_test.go` 在随机切块的流上比对两者的输出，要求逐字节相同。测试用的 `ResponseWriter` 实现了 `SetWriteDeadline`，与 `net/http` 的一样；不实现时 `ResponseController` 每次都返回一个新包装的 `ErrNotSupported`，会多出每块 2 次分配。真实 socket 上设写期限的成本不在这个数字里。

另有 `scripts/soak.sh`：对假上游开 200 条慢速流持续 5 分钟，读 `/stats` 里的内存数字，超过 60MB 则失败。CI 里不跑它，发版前手动跑。

### 6.8 热路径回归守卫（`hotpath_test.go`）

5.3 的原则（请求体只扫一遍，不解码）靠自觉守不住：加一个功能时顺手写一句 `bytes.Contains(body, …)` 或 `json.Unmarshal(body, …)`，测试照样通过，基准也未必看得出来。下面两个测试随 `go test ./...` 一起跑，让这类改动在评审时露出来。两个都不计时，结果是确定的。

**源码检查（`TestBodyScanAnnotations`）**。用 `go/ast` 扫描包里的非测试文件，找出会读完或拷贝整个操作数的调用：

- `bytes.Contains`、`bytes.Index`、`bytes.LastIndex`、`bytes.Count`、`bytes.Split`、`bytes.Replace`、`bytes.ReplaceAll`；
- `json.Unmarshal`、`json.Valid`、`json.NewDecoder`、`json.Marshal`、`json.Compact`、`json.Indent`；
- comet 自己的整遍查找 `scanMarks`、`marksInEdits`、`attachWords`、`nextByte`（`markers.go`，见下；它们在 `markers.go` 内部互相调用不算，那就是这一遍本身）。

每一处都必须带一条 `// bodyscan: <类别>: <理由>` 注释，写在调用的上一行（或同一行），或者写在所在函数的文档注释里（覆盖整个函数）。没有注释就失败，报错里给出文件、行号和三种写法。类别只有三种：

| 类别 | 含义 |
|---|---|
| `bounded` | 操作数不是请求体，或者是有上限的一小段：上游错误体（64 KiB 以内）、响应的 2 KiB 尾窗口、负载开头的几百字节、单个带转义的字符串字面量 |
| `gated` | 要先过一道便宜的预筛，或者只在失败与重试路径上，或者在默认关闭的开关后面 |
| `hot` | 某一类请求每次都要付的整遍扫描。数量记在测试的 `hotScanBudget` 表里，按「文件:函数」逐项比对，多一处少一处都失败 |

不接触请求体的文件整个豁免，名单是测试里的 `scanExempt`，每个文件带一句理由：凭据、目录、共享缓存、自更新、子进程输出，以及响应侧的 `stream.go`、`chatfix.go`、`gemini_resp.go`、`earlycommit.go`，还有默认关闭的 `search.go`。新文件默认要检查。没有覆盖到任何调用的注释也算失败，注释不会过期后留在原地。

`hot` 还有两条额外的规则，都是针对逐个标记整遍查找这种写法：

- `hot` 的调用不能写在循环里（按标记循环就是每个标记一遍）。例外记在 `hotScanLoops` 里并写明理由，目前有 `extractDataURLImages`（从上一次命中的位置接着找，合计一遍）和 `mpDelim`（同理，见 2.6）。
- `hot` 的 `bytes.Contains` / `Index` / `LastIndex` / `Count` 不能找以 `"` 开头的标记（原因见下面的「标记扫描」），报错里指向 `scanMarks`。能认出的写法：就地的字面量、用这种字面量（或其列表）声明的包级变量与常量、对这种列表 `range` 出来或由它们赋值的局部变量。运行时拼出来的标记认不出，属于下面说的盲区。

当前的 `hot` 预算：

| 位置 | 调用数 | 实际成本 |
|---|---|---|
| `body.go:initiator` | 1 | 仅 messages，只看最后一条消息的内容（`"tool_result"`，同样走 `scanMarks`） |
| `images.go:server.fitImages` | 1 | 仅 Gemini 入口：翻译后的请求体一遍 |
| `gemini_req.go:extractDataURLImages` | 2 | Gemini 请求里每个工具结果的文本一遍，命中后再扫 |
| `imagesapi.go:mpDelim` | 1 | 仅 multipart 的图片请求：找分隔符，每次从上一次命中之后接着找，合计一遍，`multipartModel` 最多看 64 个部分（见 2.6；也记在 `hotScanLoops` 里） |

chat、messages、responses 请求的标记扫描在 `scanRequest` 的顶层扫描里顺带完成（见下），不另占一遍，所以不在表里。开着附件转换器时附件词那一遍只在请求体有文件块标记时才走（`mkFile`，见下），记为 `gated`；`reqInfo.markers` 只在请求体换掉、标记作废之后才会扫，代理里没有这样的调用，也记为 `gated`。要多找一个标记，加进 `scanMarks`（`marksAt`）并在 `reqInfo.want` 里要它，不增加遍数。

**标记扫描（`markers.go`）**

不用 `bytes.Index` 逐个找标记，问题出在标记的第一个字节。`bytes.Index` 先用 `IndexByte` 找首字节，首字节对上而后面对不上的次数一多，就换成通用的子串查找，并且不再换回来。JSON 请求体一开头全是引号，所以以 `"` 开头的标记（`"image_url"`、`"input_audio"` 等）从头几十个字节起整个请求体都走慢的那条路，约 1.5 GB/s。同一段 5MB 文本，前面不带那几十个字节的 JSON 开头时找 `"image_url"` 是 0.18 ms，带上就是 3.6 ms（Go 1.27，arm64 Neoverse-N1；其它架构没有测）。不以 `"` 开头的附件标记在真实文本上也不快：三遍合计约 10 ms / 5MB，因为首字节 `a`、`w` 在正文里每十几到几十个字节就出现一次，每次都要重新进入 `IndexByte`（在 `lorem ipsum` 这种不含 `a` 和 `w` 的文本上可达 28 GB/s，不代表真实请求）。

`scanMarks(b, want)` 返回一个位集合（`markSet`），每一位是一组标记，含义与对其中每个标记做 `bytes.Contains` 逐字节相同：

| 位 | 标记 | 用途 |
|---|---|---|
| `mkImageURL` / `mkInputImage` / `mkTypeImage` | `"image_url"`；`"input_image"`；`"type":"image"`、`"type": "image"` | chat / responses / messages 的 vision 标记与 `fitImages` 的预筛 |
| `mkParts` | `"input_audio"`、`"audio_url"`、`"video_url"`、`"type":"file"`、`"type": "file"` | 剔除不支持的内容块的预筛 |
| `mkToolResult` | `"tool_result"` | messages 的 initiator |
| `mkAttach` | `.docx"`、`wordprocessingml`、`application/octet-stream`、`application/zip` | 附件转换的预筛；与 `mkFile` 一起要时只在 `mkFile` 也在时才算有（下面） |
| `mkFile` | `"file_data"`；`"type"` 后面任意 JSON 空白、冒号、任意空白，再接一个可能解码成 `document` 的字符串（`document` 加引号，或 `document` 的前 0 到 7 个字母加反斜杠） | `findAttachments` 返回的每个块都有其中之一，附件预筛的另一半（见下） |

做法与等价性：

- **按引号走一遍**。前三行的每个标记都以 `"` 开头，`.docx"` 以 `"` 结尾，所以任何一次出现都从（或到）某个引号的位置开始；逐个看请求体里的每个引号，在该位置比对全部标记（按下一个字节分支），找到的与 `bytes.Contains` 找到的完全相同，不多不少。它不依赖 JSON 是否合法，也不区分引号是否被转义，是纯子串语义。引号之间的字节用 `IndexByte` 跳过，base64 负载因此是 memchr 的速度；引号密集的地方（JSON 结构）先 8 字节一组地看，32 字节内没有引号才调 `IndexByte`（进入一次约 15 ns，每个引号都付就太贵）。
- **另外三个附件标记**不含引号，只在要 `mkAttach` 且 `.docx"` 没有命中时再走一遍（`attachWords`）；同时要 `mkFile` 时（代理就是这样要的），还要找到过 `mkFile` 的标记才走（`wordsWanted`）。三个标记各有一个后面跟着特征字节的 `p`（`word-pr-ocessingml`、`a-pp-lication/`），于是只找 `p`，在每个 `p` 处核对前后文。每次出现都含这个 `p`，所以同样是精确的。三者共有的字母里 `p` 在正文中最少。
- **一个请求只扫一遍**。`handleGenerate` 把要的位放进 `reqInfo.want`，结果记在 `reqInfo` 里（`marks`、`marked`），由 `reqInfo.markers` 取用；由 `scanRequest` 的顶层扫描顺带算出（见下）。附件转换替换了请求体时结果作废，对新的字节重扫，所以每个预筛看到的都是当时的请求体字节。之后每一处替换或改写请求体的地方（改写、`fitImages`、重试前的清理）也都把结果作废。
- **改写之后的 `fitImages`**。改写前没有图片标记时，只扫各条改写写入的字节及其两侧各 32 字节（`marksInEdits`）。标记若整个落在原样保留的字节里，改写前就已存在，与前提矛盾；所以新请求体里的任何标记必然碰到某条改写，32 不小于最长的标记，窗口一定盖住它。结果与整遍重扫相同。位置是按 `applyEdits` 就地排好序的那个切片算的；传进来的改写若不是有序且互不重叠，就整遍重扫。改写前有图片标记时（改写可能把它删掉），对新请求体整遍重扫。两种情况都与整遍重扫的结果相同，没有用「宁可多报」来换。
- **不按消息结构判断**。vision 标记决定 `Copilot-Vision-Request` 头，不只是预筛；标记也会出现在 `messages` 之外（比如工具定义里名叫 `image_url` 的参数）。按结构判断会改变判断的内容，所以这里只决定查找的办法，判断仍是子串语义。
- **`extractDataURLImages` 不走这条路**。它找的 `data:image` 以 `d` 开头，实测 1.5 到 5 GB/s；换成按 `:` 找在 base64 和正文上更快，在代码和 JSON 文本上更慢，没有净收益。

等价性由 `markers_test.go` 保证：被 `scanMarks` 取代的三个预筛原样留在测试文件里作参照，对每个输入、每一种 `want`（128 种；`mkFile` 的参照是一个正则表达式，见下）比对。输入包括每个标记放在缓冲区开头和结尾、被缓冲区末尾截短、自身重叠、与其它标记两两重叠、被填充字节（引号、反斜杠、`p`、base64）隔开；由标记碎片、转义和结构字节随机拼成的 6 万个请求体；真实形状的请求体在随机位置插入每个标记；`marksInEdits` 对随机改写与整遍重扫比对；另有模糊测试 `FuzzScanMarks`。

实测（`BenchmarkMarkerGates`，arm64，5MB 请求体，标记不出现；`old` 是三个参照预筛按请求实际调用的次数合计）：

| 请求体 | 三个预筛 old | 标记扫描 new |
|---|---|---|
| chat 纯文本 | 35.7 ms | 2.2 ms |
| chat 带工具历史 | 35.4 ms | 3.9 ms |
| chat，唯一的图片在最后一条消息 | 35.2 ms | 2.2 ms |
| messages（`tool_use` / `tool_result`） | 24.5 ms | 4.2 ms |
| responses（`function_call`） | 16.9 ms | 3.7 ms |
| chat，一张 5MB 的 base64 图片在最前面 | 19.0 ms | 0.36 ms |

已知的代价：成本取决于引号（和 `p`）的密度，每个候选位置约 7 到 15 ns（主要是分支预测失败和重新进入 `IndexByte`）。全是引号的 5MB 请求体（`"","",…`）25 ms，与逐个 `bytes.Contains` 的 26 ms 持平。附件那一遍在 `p` 多于每 16 个字节一个时（正文、代码、base64 都到不了这个密度）改用三次 `bytes.Contains`，从放弃的那个 `p` 往前 32 字节处接着找，结果仍然精确：`pxpx…` 的请求体 0.7 ms（三次 `bytes.Contains` 1.9 ms），`BenchmarkAttachmentGate5MB` 的 `lorem ipsum`（每 12 个字节一个 `p`，没有 `a` 和 `w`）与三次 `bytes.Contains` 相同。密度略低于 1/16 而又不含 `a`、`w` 的文本是剩下的最坏情形，约 3 ms（三次 `bytes.Contains` 0.7 ms）。真实正文上附件那一遍是 1.4 到 2.2 ms（三次 `bytes.Contains` 约 10 ms）。都是线性的，没有退化成平方的输入。

**标记扫描并入顶层扫描**（`topmarks.go`）。单独的标记扫描比顶层扫描还贵（`BenchmarkScanRequestParts`，5MB）：纯文本 chat 0.73 ms 对顶层扫描 0.56–0.60 ms，带工具历史的 chat、messages、responses 2.6–2.9 ms 对 1.9–2.2 ms，所以两者合成一遍。顶层扫描接受的请求体里，右花括号之前的每个 `"` 它都经过：字符串的起止和字符串里转义的引号，`skipString` 逐个停在上面；容器里括号计数逐字节读，碰到 `"` 就交给 `skipString`；标量里的引号（`skipValue` 逐字节读）也看得到；成员之间只有空白和 `{}:,`；`walkArray` 放弃的数组从 `[` 起用括号计数重读，整段都盖住，同一个引号看两次不改变结果。所以在这些位置调 `marksAt`（上下文仍是整个请求体，跨过字符串边界的 `"type":"image"` 照样认得），再把右花括号之后的引号补上，看到的引号与 `scanMarks` 相同，结果也相同。扫描失败时请求以 400 拒绝，用不到标记结果。

- 每个引号先用后面两个字节查两张 256 项的表（`markLead`、`markLead2`），开不了任何要找的标记就不调 `marksAt`；要找的组都找到后不再看引号，对应 `scanMarks` 的提前返回。`TestMarkNextExact` 对全部两字节组合验证这一步不漏。`.docx"` 以引号结尾，另用前一个字节判断（`markEnd`：要附件组且前一个字节是 `x`），`TestMarkNextExactDocx` 对每种 `want`、引号前后全部单字节与双字节组合验证两步合起来不漏。
- `scanTopMarks` 是 `skipString`、`skipValueDepth`、`walkArray`、`scanTopEnds` 加上这一步的副本，约 200 行代码。通用的这几个函数保持原样，`field`、`eachMember`、Gemini 翻译器等几十处调用方不受影响。
- 在 `scanRequest` 里、标记扫描还没做过时用。
- **附件组也在这一遍里找**。`.docx"` 以引号结尾，只能结束在字符串的起止引号、标量里的引号或右花括号之后的引号上：字符串里转义的引号前面是反斜杠，`.docx"` 结束不了；跟在偶数个反斜杠后面的结束引号前面也是反斜杠。所以 `skipString` 找到结束引号以后，在起止两个引号上各查一次（`docxEnds`，前一个字节是 `x` 时才调），标量和右花括号之后的引号照常查，结果与 `scanMarks` 相同。这一步放在 `skipString` 的出口，不放在逐个引号的循环里：放在循环里时，即使不要附件组，引号密的请求体也慢约 4%；也比在四个调用处各加一个内联的辅助函数快（带附件组时快 4%–9%，不要附件组时两者相同）。代价是不要附件组时多了 `.docx"` 的检查：`BenchmarkScanRequestReal` 慢 1%–3%（0.01–0.07 ms），在 `ServeHTTP` 里看不出来。另外三个词不以引号为界，在扫描之后另走一遍（`attachWords`），条件与 `scanMarks` 里一样：要附件组，且 `.docx"` 没有命中。
- **附件预筛在 `scanRequest` 之后**（`prepareGenerate`，从 `handleGenerate` 拆出来，转发之前的工作都在里面）。顺序是：`scanRequest`（带上全部标记），出错回 400；附件预筛读 `ri.marks`，命中才找附件块；转换换掉了请求体，就把 `ri` 恢复成扫描前的样子（`ep`、`requestID`、`acct`、`compact`、`want`，去掉附件组），对新字节再跑一遍 `scanRequest`。`scanRequest` 拒绝的请求体不会被转换：`findAttachments` 靠 `scanTop` 找块，接受的请求体与 `scanRequest` 相同，这种请求体上找不到块。转换了的请求体扫两遍（旧字节、新字节）。
- 合成的一遍只比单独的顶层扫描多 0.1–0.7 ms（messages 最多，每个 `"type"` 键都要核对），见 6.7。
- 等价性：标记扫描单独一遍的 `scanRequest` 作为参照留在 `topmarks_ref_test.go`。`topmarks_test.go` 逐项比对 `scanTopMarks` 与 `scanTopEnds` 加 `scanMarks`（32 种组合），以及两版 `scanRequest` 填出的整个 `reqInfo`（各端点、各种 `ri.want`、标记扫描已做与未做）：标记放在键、值、标量、数组元素、`walkArray` 放弃的数组、右花括号之后，被截短或被转义拆开；5 万个随机请求体；真实形状的请求体插入标记、随机改字节；模糊测试 `FuzzScanTopMarks`。
- 附件组的等价性：`topmarks_attach_test.go` 用同样的办法比对带附件组的 `scanTopMarks` 与 `scanMarks`（各种 `want`）：四个附件词放在键、值、标量、数组元素、`walkArray` 放弃的数组、右花括号之后，`.docx"` 的结束引号前面有单个或成对的反斜杠，被截短；3 万个随机请求体；真实形状的请求体；模糊测试 `FuzzScanTopMarksAttach`。预筛先单独扫、再 `scanRequest` 的参照流水线留在 `prepare_ref_test.go`（`prevPrepareGenerate`，其中的 `scanRequest` 是 `topmarks_ref_test.go` 的那版，不用 `topmarks.go` 的代码）。`prepare_equiv_test.go` 在五个端点（chat、messages、`/responses`、`/responses/compact`、embeddings）上跑两版，比对整个 `reqInfo`、发往上游的字节、缓冲的空位与容量、回给客户端的错误（状态、头、体）、访问日志项、各计数器和日志行。配置有五种：默认，附件转换关，剔除关，图片处理关，开上下文检查。请求体有 5641 个，共 35630 次：
  - 手写的 165 个，每个端点、每种配置、带与不带 `X-Session-Id` 都跑。文件有真实的 .docx 两个、不是 .docx 的 zip、坏 zip、OLE 头，配六种 MIME，写成 chat 的 `file` part 和 messages 的 `document`；另有转换之后再剔除内容块和标图片、两个文件、超过上下文、模型不对或缺 model、只有标记没有块、`scanRequest` 拒绝而里面有能转换的块、空请求体等情形。
  - 真实形状的请求体（1KB、6KB）在最后一条消息里加文件块，加上随机改、删、插字节，截断，插标记得到的，共 1476 个，每个端点跑一次，配置轮换。
  - 4000 个随机请求体，一半在随机位置插入文件块（1307 个能让附件预筛命中），每个端点跑一次，配置随机。
  - 走到转换器的有 754 次（转成功或失败）。

  另外，手写的请求体在默认配置和附件转换关掉时各走一遍完整的 `ServeHTTP`（1650 次），比对假上游收到的字节与 `X-Initiator`、`Copilot-Vision-Request` 两个头，以及没有转发的请求的回应。去掉 `ri` 的恢复，或让 `markEnd` 漏掉一种情形，这些测试都会失败。

**附件预筛加文件块标记**（`mkFile`）。附件转换开着时，chat 与 messages 请求体里没有 `.docx"`（几乎所有请求都没有）时，三个不带引号的词要另走一遍（`attachWords`）。5MB 真实形状的请求体上这一遍约 1.4–1.6 ms（`BenchmarkScanRequestAttach` 的 `words` 与 `BenchmarkScanRequestReal` 之差），占整个处理函数（`BenchmarkServeReal`）的 13%–23%。Claude Code 走 messages，每个大请求都要付，而这些请求几乎都不带文件。所以这一遍只在请求体里有文件块标记时才走。

- 做法：一组标记 `mkFile`（见上面的表），两个标记都以引号开头，在顶层扫描里顺带找：`markLead` 里有 `f`，`markLead2` 里 `i` 有对应的位，`"type"` 本来就在筛选里。`mkAttach` 与 `mkFile` 一起要时，三个词只在找到过 `mkFile` 的标记、又没有 `.docx"` 时才找（`wordsWanted`），`mkAttach` 也只在 `mkFile` 在时才算有（`narrowAttach`）。代理两个一起要（`prepareGenerate`），转换换掉请求体之后两个都不再要。不要 `mkFile` 时 `mkAttach` 就是四个附件标记之一，参照流水线（只要 `mkAttach`）按这个含义走。
- 为什么结果与只看附件标记相同：只看附件标记时（记作 G：四个附件标记之一），预筛打开就调 `convertAttachments`；代理要 G 并且 F（`mkFile` 的标记之一）。没有 F 的请求体上 `findAttachments` 一个块也找不到，`convertAttachments` 什么都不做就返回 nil：不跑转换器，不计数，不记日志，也不写转换缓存，与预筛打开而没有块可转换时完全一样。所以只要 `findAttachments` 返回的每个块都有 F 的一个标记，结果就逐项相同：
  - chat：块里的 `field(b, field(b, blk, "file"), "file_data")` 是字符串。`field` 用 `scanTop` 找键，按原始字节比较，所以请求体里一定有原样的 `"file_data"`。
  - messages：`strValue(b, field(b, blk, "type"))` 是 `document`。键同样是原样的 `"type"`；`scanTop` 在冒号两边跳过 JSON 空白（空格、制表、回车、换行），值从引号开始，到第一个前面不是奇数个反斜杠的引号结束。字符串里没有反斜杠时 `strValue` 原样返回，值就是 `"document"`。有反斜杠时由 `json.Unmarshal` 解码：第一个反斜杠之前的字节（其中不会有引号）原样输出（不是合法 UTF-8 时变成 U+FFFD，有控制字符时解码失败得到空串），每个转义至少产生一个字符；要得到八个 ASCII 字母 `document`，这些字节只能是它的前 n 个字母，n < 8，后面跟着反斜杠。从键的引号起看，就是表里第二个标记（`typeMarks`、`mayBe`）。

  证明写在 `markers.go` 的 `mkFile` 处。`findAttachments` 的注释写明：它以后多认一种块，就要在这里加一个标记。
- `reqInfo.marks` 与 `scanMarks(b, want)` 逐位相同：`scanMarks` 自己按同一条规则算（`wordsWanted`、`narrowAttach` 两处共用），`scanTopMarks` 与它对全部 128 种 `want` 比对。读 `mkAttach` 的只有附件预筛，它要的正是同时要两组时的含义：有附件词，并且可能有文件块。
- `mkFile` 的第二个标记允许任意多的空白，可能比 `markSpan` 长，`marksInEdits` 要它时整遍扫（代理不这样要，它只问图片组）。
- 成本：`"type"` 键本来就要核对（messages 要 `"type":"image"`，chat 要 `"type":"file"`）。客户端都写成 `"type":"`，这种写法在 `marksAt` 里内联判断，只看值的第一个字节：`i` 只可能是 image，`f` 只可能是 file，`d` 或反斜杠才去比 `document`；带空白的写法交给 `typeMarks`。全部交给 `typeMarks` 时，`BenchmarkScanRequestReal` 的 messages 会慢 3.6%–4.9%（每个 `"type"` 键多十几纳秒），内联之后在噪声范围内。
- 多久触发一次：基准的六种真实形状的请求体，以及 Claude Code 形状的请求体（缓存的 system、带 JSON schema 的工具定义、thinking、参数里有 `file_path` 的 `tool_use`、文本和图片两种 `tool_result`）都没有 `mkFile` 的标记（`TestFileMarkQuiet`），不走附件那一遍。会触发的只有带文件块的请求：chat 的 `file` part；messages 的 `document` 块，包括 Claude Code 读 PDF 时发的那种（`application/pdf` 不在 G 里，只是多走附件词那一遍，不转换）；以及某个 `"type"` 的值以 `document` 的前几个字母加转义开头，常见的 JSON 编码器不这样写字母。
- 测试（`attachgate_test.go`）：
  - `TestFileMarkCoversAttachments`：43 种块的写法（`findAttachments` 接受的 20 种、差一点接受或不相干的 23 种：键的顺序，冒号两边的空白，值里的 `\u` 转义（含大写十六进制），重复的键，`file_data` 不是字符串，键被转义，`\/`，块套在 `tool_result` 里，图片块等），每种配三种相邻内容（无、附件词、`.docx"`）和两个位置，共 258 个请求体，先核对每种写法在它的端点上确实被接受或不被接受；再把空白和转义随机改写 7740 次（其中 3600 个有块）、随机改一个字节 7740 次、放进随机的 JSON 6000 次，加上 `prepare_equiv_test.go` 的手写与真实形状的请求体：凡是 `findAttachments` 在 chat 或 messages 上找到块的，`scanMarks`、顶层扫描和单独写的正则表达式（`fileMarkRE`）都必须找到 `mkFile`。模糊测试 `FuzzFileMarkCoversAttachments`。
  - `markers_test.go` 的参照包括 `fileMarkRE` 和同一条规则，`scanMarks`、`scanTopMarks`、两版 `scanRequest` 的比对覆盖 128 种 `want`。`mkFile` 的几种写法在 `allNeedles` 里，所以 `TestMarkNextExact`、`TestMarkNextExactDocx` 对首字节 `f` 同样穷举检查。
  - `prepare_equiv_test.go` 比对整条流水线与参照（`prevPrepareGenerate` 只要 `mkAttach`）：`reqInfo` 的每个字段、发往上游的字节、缓冲、错误回应、访问日志项、计数器、日志行。`reqInfo` 里允许的差别只有一处，逐位核对（`fileMarkDiff`）：没有转换时 `want` 多了 `mkFile`，`marks` 里的 `mkFile` 与正则表达式的结果相同，`mkAttach` 只在 `mkFile` 在时保留。`TestPrepareEquivGate` 在那 258 个请求体上、五个端点、五种配置、带与不带会话头各跑一次（12900 次），附件转换开着的 chat 与 messages 里预筛打开 2800 次，只看 G 会打开而加上 F 后不开的 784 次（有附件词或 `.docx"` 而没有文件块标记）；`TestPrepareThroughProxy` 加上这些请求体走完整的 `ServeHTTP`。`prepare_equiv_test.go` 的 5641 个请求体也都通过。
  - 去掉 `mayBe` 的转义分支、只认没有空白的写法、去掉 `markLead2` 里 `i` 那一项为 `mkFile` 设的位、去掉 `narrowAttach`、转换之后仍要 `mkFile`，上面的测试都会失败。

**运行时检查（`TestBodyAllocBudget`）**。对每种有代表性的请求，用约 600 KiB 的请求体直接调真实的 `ServeHTTP`（假上游读请求体但不保留），用 `runtime.MemStats.TotalAlloc` 量出处理一个请求时整个进程分配的字节数，测量期间关掉 GC（见下文），取 9 次里的最小值，再与请求体大小相比。请求体小于 1MB，读入缓冲和改写缓冲都来自池，剩下的是与请求体大小无关的固定开销。只要有人对请求体做了 `json.Unmarshal`、整体拷贝，或者按消息数分配，这个比例就会到 100% 以上或明显上升。

| 请求类型 | 入口与模型 | 实测 | 预算 |
|---|---|---|---|
| chat 文本 | `/chat/completions`，chat-m | 8% | 20% |
| chat 带工具历史 | `/chat/completions`，gemini-x | 8% | 20% |
| chat 图片 | `/chat/completions`，一张 600 KiB 的 data URL | 10% | 20% |
| messages（`tool_use` / `tool_result` 历史） | `/v1/messages` | 8% | 20% |
| responses（`function_call` 历史） | `/responses` | 8% | 20% |
| Gemini 文本 | `generateContent` | 24% | 40% |
| Gemini 带工具历史 | `generateContent` | 48% | 75% |
| Gemini 图片 | `generateContent`，一张 600 KiB 的 `inlineData` | 10% | 20% |

透传的几种约 50 KB，是 `net/http` 与转发的固定开销。Gemini 的两种历史类请求明显更高：翻译器为每条消息和每个工具结果建中间结构，分配随历史长度增长。工具结果与调用参数在序列化时直接转义写入（11.5），不经中间缓冲；其余的中间结构还在，预算按此留了余量。

`TestBodyAllocBudgetCatchesDecode` 反过来验证守卫本身有效：给同一个 chat 请求加一个不支持的内容块，让它走 `stripChatParts` 的解码路径，分配量必须超过请求体大小，并且至少是干净请求的 4 倍。

`-race` 下这两个运行时测试跳过：竞态检测器会让 `sync.Pool` 随机丢弃缓冲，量出来的不再是代码的行为。源码检查在两种模式下都跑。

运行时测试在测量期间用 `debug.SetGCPercent(-1)` 关掉 GC。只靠「取最小值」躲不开 GC：`GOGC=5` 或 `25` 时每个请求中途都会回收、清空缓冲池，Gemini 的几种会量出 185%–230%，必然失败。关掉 GC 后，在 `GOGC` 为 5、25、50、100、off，`GOMAXPROCS` 为 1 和 8 的组合下结果逐项相同；`TestBodyAllocBudgetSmallGOGC` 固定在 `GOGC=5` 下再量一次。`hotScanBudget` 的键对方法写成 `文件:类型.方法`，不同类型上的同名方法不会算到一起（`TestScanFuncName`）。

**源码检查的盲区**：

- 不在名单里的整遍操作：`strings.Contains(string(body), …)`（还多一次拷贝）、`bytes.IndexByte`、`bytes.Fields`、`bytes.Equal`、`regexp`、手写循环。`IndexByte` 是 `skipString` 的基本操作，列进去每一处都要注释，得不偿失。
- 写在函数文档注释里的 `gated` / `bounded` 覆盖整个函数：以后往这个函数里加的调用自动被放行，注释里的理由未必还成立。评审改到这类函数时要重读那句理由；`hot` 不受影响，数量变了一定失败。
- 名单里的 `json.Marshal` 多数是在编码与请求体无关的小值，注释是纯负担。没有按参数类型豁免：`go/ast` 不做类型检查，分不清参数是不是请求体。

**两个测试都看不到的**：用 comet 自己的片段扫描原语（`scanTop`、`field`、`forEachElem`、`nextElem`）对请求体多走一遍，既不分配也不调用上面列的函数，两个测试都不会报。这类改动要靠评审和 6.7 的基准（`BenchmarkScanRequest` 的 5MB 档、`BenchmarkScanRequestReal`、`BenchmarkServeReal`）。

---

## 7. 可观测性

### 7.1 `/healthz`
不需要 token。回 200 和 `ok`；只有排空期间（见 9.8）回 503。不输出任何细节。服务端没有账号，所以健康与否和任何账号无关。

### 7.2 `/stats`
不需要 token，JSON。内容：
- 进程：`version`、`uptime_seconds`、`goroutines`、堆内存（`heap_alloc`、`sys`，取自下面 `runtime` 的同一份采样）、在途请求数（`inflight`）、请求体预算占用（`body_budget_use`）。
- 计数：`requests`（按 `端点 状态码` 计）、上游尝试结果（`attempts`）、重试次数（`retries`）、透传的流字节数（`stream_bytes`）、token 刷新结果（`token_refresh`）、各可选功能的计数（`features`，含 `truncated_outputs`、`shared_lock_timeouts`、`shared_lock_skips` 等）。
- `accounts`：当前缓存的客户端账号数（一个数字）。
- `stream_cuts`：没有以协议的最后一个事件结束、补了错误的透传流，按 `端点 原因` 计（5.8）。
- `runtime`：运行时的状态，见下。
- `tool_schema_cache`：Gemini 工具翻译的缓存，见 11.14。
- `client`：当前的客户端身份（UA、版本、API 版本和各自的来源），见 8.5。
- 不含任何单个账号的数据，永远不出现 token 或其任何片段。

**`runtime`**（`runtimestats.go`）。数字取自 `runtime/metrics`，读的时候不停世界；不用 `runtime.ReadMemStats`，因为它每次都要停世界，轮询得越勤停得越多。一份采样保留 1 秒（`runtimeSampleEvery`），其间的轮询拿同一份，所以频繁轮询只花一次加锁和拷贝，数文件描述符每秒最多一次。轮询者先读时钟再等锁：读时钟早于这份采样的（另一个轮询者先拿到锁取了新采样），拿这份采样、年龄算 0，不重新采样，采样时间也不会往回走。`sample_age_seconds` 是这份采样的年龄；顶层的 `heap_alloc`、`sys` 也来自它，含义与 `MemStats.HeapAlloc`、`Sys` 相同，最多晚 1 秒。`/stats` 先编码再写出：编码不了（比如出现 NaN）时回 500，并记 `stats not encoded`。

数字都不超过 2^53：JSON 数字超过 2^53 时，按 float64 解析的客户端（JavaScript 等）拿到的值可能不准。表示“没有上限”的大数因此报为 -1。

| 字段 | 含义 |
|---|---|
| `go_version`、`uptime_seconds` | Go 版本；进程运行的秒数 |
| `gomaxprocs`、`gomemlimit_bytes`、`gogc_percent` | 生效中的设置。`gomemlimit_bytes` 为 -1 表示没有限制（运行时给的是 `math.MaxInt64`；2^53 字节即 8 PiB 以上的限制也报为 -1）；`gogc_percent` 为 -1 表示关闭 |
| `goroutines` | `runtime.NumGoroutine()`，不含运行时自己的（go1.27 的 `/sched/goroutines:goroutines` 含） |
| `heap_objects_bytes` | 堆上的对象，活的和还没清扫的死对象，同 `MemStats.HeapAlloc` |
| `heap_inuse_bytes` | 在用的 span，同 `HeapInuse` |
| `heap_objects` | 堆上的对象数 |
| `heap_live_bytes`、`heap_goal_bytes` | 上一轮 GC 标记为活的字节；下一轮 GC 开始时的堆大小（GOGC 与 GOMEMLIMIT 一起决定） |
| `memory_total_bytes` | 运行时映射的全部内存，同 `Sys` |
| `alloc_bytes_total`、`alloc_objects_total` | 启动以来的累计分配；对象数含 tiny 对象，同 `TotalAlloc`、`Mallocs` |
| `alloc_bytes_per_second`、`alloc_rate_seconds` | 与上一份采样之间的分配速率和这段间隔（第一份从进程启动算起）。轮询者共用采样，所以间隔是相邻两次采样之间，至少 1 秒 |
| `gc_cycles` | 完成的 GC 轮数 |
| `gc_pause_seconds` | 启动以来 GC 停世界暂停（每轮两次）的 `p50`、`p90`、`p99`、`max`，取运行时直方图里所在桶的上界 |
| `gc_cpu_fraction`、`gc_cpu_fraction_busy` | 启动以来 GC 用的 CPU 占可用 CPU（GOMAXPROCS 乘时长，同 `MemStats.GCCPUFraction`）和占实际用掉的 CPU（去掉空闲）的比例。运行时在每轮 GC 结束时更新这几个数 |
| `open_fds`、`fd_limit` | 只在 Linux 上有。`open_fds` 是打开的文件描述符数：Linux 6.2 起是 `/proc/self/fd` 的大小，一次 `stat`，不占描述符，描述符用完时照样数得出；更早的内核那里大小为 0，就用 `getdents64` 数它的项（不建名字），这要打开目录，描述符用完时为 -1。`fd_limit` 是 `RLIMIT_NOFILE` 的软上限，-1 表示不限 |
| `sample_age_seconds` | 这份采样的年龄 |

实测（arm64，GOMAXPROCS=4，`BenchmarkServeStats`，空闲的进程）：用保留的采样每次 `/stats` 37 µs，取新采样 49 µs，约 123 次分配、12 KB，都不停世界。停世界的代价不在轮询者自己：每次都要等所有在跑的 goroutine 停下，处理请求的也在内。`TestStatsDoNotStopTheWorld` 用 `/sched/pauses/total/other:seconds` 检查 `/stats` 不停世界（同一个计数里 `ReadMemStats` 每次加 1）。

comet 不提供 pprof：`net/http/pprof` 一被导入就把处理函数注册到 `http.DefaultServeMux`；在 unix socket 上另开它，要一个新的配置项、第二个监听器，以及对 socket 所在目录的属主与权限检查（同一台机器上的两个实例还要各用各的路径）。

### 7.3 `/metrics`
不需要 token。手写 Prometheus 文本格式（0.0.4），不引入客户端库（`metrics.go`）。内容与 `/stats` 一致：运行时的数取自 `/stats` 的同一份保留采样（`runtimeSnapshot`，7.2），抓取不停世界，也不比 `/stats` 采样得更勤。每个族先 `# HELP` 再 `# TYPE`，族不交错，带标签的按标签排序，标签值按格式转义，输出的缓冲取自池。

含义与标准 Go、process 采集器的指标相同的用标准名，现成的面板可以直接用：`go_info`、`go_goroutines`、`go_sched_gomaxprocs_threads`、`go_gc_gogc_percent`、`go_gc_gomemlimit_bytes`（关闭或没有限制时为 `+Inf`）、`go_memstats_{heap_alloc,heap_inuse,next_gc,sys}_bytes`、`go_memstats_heap_objects`、`go_memstats_alloc_bytes_total`、`go_memstats_mallocs_total`、`go_gc_heap_live_bytes`、`go_gc_duration_seconds`（summary：0.5、0.9、0.99、1 分位是启动以来单次暂停的分位，`_count` 是 GC 轮数，`_sum` 由运行时直方图按桶中点估算；标准采集器给的是最近若干轮每轮的暂停，HELP 里写明了差别）、`go_memstats_gc_cpu_fraction`、`process_start_time_seconds`、`process_open_fds`（数不出时不输出）、`process_max_fds`（不限时为 `+Inf`）。`/stats` 里表示「没有上限」的 -1 在这里一律是 `+Inf`。

其余以 `comet_` 开头：`comet_requests_total{endpoint,status}`、`comet_stream_cuts_total{endpoint,reason}`（5.8）、`comet_upstream_attempts_total{result}`、`comet_token_refresh_total{result}`、`comet_feature_total{event}`（`/stats` 的 `features`）、`comet_retries_total`、`comet_inflight`、`comet_accounts`（缓存的客户端账号数）、`comet_body_budget_bytes`、`comet_stream_bytes_total`、`comet_tool_schema_cache_{hits,misses,evictions}_total`、`comet_tool_schema_cache_{entries,bytes}`（11.14）、`comet_gc_cpu_busy_ratio`、`comet_build_info{version}`、`comet_client_info{user_agent,version,source,api_version,api_source,auto_update}`（8.5 的客户端身份）。

不输出的只有 `alloc_bytes_per_second`、`alloc_rate_seconds`（用 `rate()` 算）、`sample_age_seconds` 和顶层的 `goroutines`（`go_goroutines` 是采样里的那个）。`TestMetricsMatchStats` 逐个检查 `/stats` 的数在 `/metrics` 里同值，或者在不输出的名单里，所以给 `/stats` 加数字时要么导出，要么列进名单。`TestMetricsFormat` 用一个严格的解析器检查整个输出。

不做直方图，延迟看访问日志。

### 7.4 访问日志
每个请求一行 logfmt，写到 stderr（设了 `COMET_LOG_FILE` 时写到那个文件）：

```
ts=2026-12-03T10:00:00Z id=4f1c... ep=chat model=gpt-x up_model=gpt-y acct=ab12cd34 status=200 tries=1 stream=1 init=agent ttfb_ms=412 dur_ms=8731 in=18234 out=40211 in_tok=5120 out_tok=803 cached_tok=4096 reason_tok=256 max_out=8192 finish=stop
```

- `up_model` 只在发往上游的模型名与 `model` 不同时出现；`ttfb_ms` 是上游响应头的时间，没有时省略。
- `in`、`out` 是客户端发来和收到的字节数；`up_in` 是发往上游的请求体字节数，只在请求体被改写（附件转换、裁图缩图、Gemini 翻译）时出现；`searches` 是这个请求里模拟联网搜索执行的次数。
- `in_tok`、`out_tok`、`cached_tok`、`reason_tok`、`finish` 来自流末尾 2KB 窗口的一次扫描，取不到就省略。不为了日志去解析每个事件。`max_out` 来自请求。见 12.8。
- `acct` 是客户端 token 的短 id（sha256 前 8 位十六进制），不是 token 本身。
- `cut`：透传流没有以协议的最后一个事件结束、comet 补了错误时的原因（`eof`、`reset`、`idle`、`no_events`，5.8）。
- `err`：失败时的简短原因。
- `COMET_LOG=access`（默认）、`error`（只记失败和事件）、`off`。
- 事件单独成行：模型目录拉取失败、`endpoints.api` 被拒等，账号只以短 id 出现。

---

## 8. 配置

没有配置文件，也不需要任何 token 或 key 文件。配置只有环境变量和一个标志 `-listen`。systemd 下用 `EnvironmentFile` 即可。优先级：标志高于环境变量，环境变量高于默认值。下面的表列出决定架构的变量；日志文件（`COMET_LOG_FILE` 等）、各可选功能（上下文报错与预检、Word、图片、视频、SVG、`fileData` 下载、联网搜索）、失败请求抽样的细项和 `install.sh` 的变量，完整的列表和默认值见 `docs/configuration.zh-CN.md`。

**写错的配置会报出来，但不拦启动**（`config.go`）。每个变量都经 `env`、`envBool`、`envInt`、`envDur`、`envSize` 这几个函数读：
- 解析不了的值记一条告警并用默认值。开关认 `1/true/yes/on` 和 `0/false/no/off`（不分大小写），别的值不当作关，所以写错一个字母不会把默认开启的功能关掉。
- `serve` 启动时，环境里每个 comet 不认识的 `COMET_*` 名字告警一次，有相近的已知名字（两处编辑以内）就一并提示；早先版本读过、现在不用的名字（`envRetired`）提示「不再使用」。告警不回显变量的值。
- 已知的名字是这几个函数读过的名字（运行时记下，所以在 `loadConfig` 里新加的变量自动算已知），加上 `envOtherNames`：之后才读的，以及 `install.sh` 和脚本用的。`TestEnvNamesKnown` 扫描非测试源码里的 `"COMET_…"` 字符串，有不在两者之中的就失败。
- 告警先留着，等日志就绪后由 `reportConfig` 写出：一条 `config warning` 事件（`var=`、`detail=`），`COMET_LOG=off` 时也写；设了 `COMET_LOG_FILE` 时另往 stderr 写一行，这样 journal 里也看得到。启动之后才读的变量（如 `COMET_UPDATE_CHECK`）的告警立即写出。
- 告警从不让启动失败：配置里一个笔误不该把一次重启变成停机。`version`、`update`、`swap` 不读这些变量，不产生告警。

### 8.1 最小启动

```sh
comet           # 监听 127.0.0.1:8787，服务端不需要任何 token
```

客户端把自己的 `gho_`、`ghu_` 或 `github_pat_` 当作 API key，例如 `Authorization: Bearer gho_xxx`。

对外提供服务：

```sh
COMET_LISTEN=0.0.0.0:8787 comet
```

### 8.2 子命令

| 命令 | 作用 |
|---|---|
| `comet` 或 `comet serve` | 启动服务 |
| `comet swap` | `comet@a` / `comet@b` 之间不中断切换，见 9.9 |
| `comet update` | 从 GitHub 安装最新发布并切换，见 9.9 |
| `comet version` | 版本与构建信息 |
| `comet help` | 用法 |

### 8.3 常用配置

| 环境变量 | 标志 | 默认 | 说明 |
|---|---|---|---|
| `COMET_LISTEN` | `-listen` | `127.0.0.1:8787` | 监听地址；有 systemd 传入的 socket 时忽略 |
| `COMET_MODEL_MAP` | 无 | 空 | 别名，`客户端名=Copilot名`，逗号分隔 |
| `COMET_LOG` | 无 | `access` | `access`、`error`、`off` |

### 8.4 调优配置

| 环境变量 | 默认 | 说明 |
|---|---|---|
| `COMET_MAX_BODY` | `16MiB` | 单个请求体上限 |
| `COMET_BODY_BUDGET` | `128MiB` | 在途请求体总量上限 |
| `COMET_MAX_CONCURRENCY` | `512` | 并发请求上限，所有账号合计（503） |
| `COMET_UPSTREAM_CONNS` | `4` | 到 Copilot 的 HTTP/2 连接数（最多 64），请求分摊在上面，见 6.3 |
| `COMET_ACCOUNT_CONCURRENCY` | `0` | 一个账号（一个客户端 token）在途请求的上限（429），`0` 不限制；不小于 `COMET_MAX_CONCURRENCY` 时不起作用；每个实例各数各的，见 6.5 |
| `COMET_HEADER_TIMEOUT` | `10m` | 流式请求等上游响应头的上限（12.7） |
| `COMET_REQUEST_TIMEOUT` | `15m` | 非流式请求等上游响应头的上限 |
| `COMET_STREAM_IDLE_TIMEOUT` | `5m` | 流空闲上限，按上游数据计 |
| `COMET_KEEPALIVE` | `25s` | SSE 保活间隔，按客户端收到的字节计，`0` 关闭 |
| `COMET_STREAM_EARLY_COMMIT` | `20s` | 流式请求等上游响应头超过这个时间就先发响应头和保活，`0` 关闭 |
| `COMET_DRAIN_IDLE` | `5s` | 退出时给长连接回 `Connection: close` 的时长，见 9.8 |
| `COMET_DRAIN_TIMEOUT` | `60s` | 优雅退出等待时间 |
| `COMET_SHARED_DIR` | 空（systemd 单元里是 `/run/comet`） | 实例间共享凭据、模型目录和缩图的目录，见 9.10 |
| `COMET_CAPTURE_DIR` 等 | 关 | 失败请求抽样，见 12.8 |
| `COMET_STRIP_PARTS` | `1` | 剔除 chat 不支持的内容块 |
| `COMET_STRIP_STALE_REASONING` | `1` | 见 5.4 |
| `COMET_PIN_ITEM_IDS` | `1` | 见 5.4 |

### 8.5 应急覆盖

这些值会随 Copilot 客户端版本过时，或只在测试时用到。

| 环境变量 | 默认 |
|---|---|
| `COMET_USER_AGENT` | `copilot/1.0.123 (client/github/cli linux v24.16.0) term/unknown`，其中版本号自动跟随，见下文；设置后固定，不再自动更新 |
| `COMET_CLIENT_AUTOUPDATE` | `1`；`0` 固定用内置的 UA 和 API 版本 |
| `COMET_CLIENT_IDENTITY_URL` | `https://raw.githubusercontent.com/comet-proxy/comet/client-identity/client-identity.json`；设为空或 `off` 不取身份文件（API 版本随之不再自动更新，UA 版本只跟 npm） |
| `COMET_NPM_REGISTRY` | `https://registry.npmjs.org`（镜像或测试；身份文件关掉或连续 7 天取不到时才用） |
| `COMET_INTEGRATION_ID` | `copilot-developer-cli`；设为别的值时客户端身份不再自动更新 |
| `COMET_API_VERSION` | `2026-09-21`，与 CLI 1.0.123 相同，自动跟随；设置后固定（与 `COMET_USER_AGENT` 互不影响） |
| `COMET_EDITOR_VERSION` | `vscode/1.104.1`（换 token 和 `copilot_internal/user` 的 `Editor-Version`，下同） |
| `COMET_EDITOR_PLUGIN_VERSION` | `copilot-chat/0.31.2` |
| `COMET_GITHUB_USER_AGENT` | `GitHubCopilotChat/0.31.2` |
| `COMET_GITHUB_API_VERSION` | `2025-05-01` |
| `COMET_API_BASE` | 空，使用每个账号的 `endpoints.api` |
| `COMET_GITHUB_API` | `https://api.github.com` |
| `COMET_UPDATE_CHECK` | `1`：启动时查询最新发布，有更新的版本就记一行 `update available`；`0` 关闭 |
| `COMET_DOWNLOAD_BASE` | `https://github.com/comet-proxy/comet/releases`（`comet update` 和更新检查用的发布地址，镜像时设置） |
| `HTTPS_PROXY`、`NO_PROXY` | 标准库原生支持 |
| `GOMEMLIMIT`、`GOGC` | Go 运行时原生支持 |

**客户端身份自动跟随**（clientver.go）：内置 UA 里的 CLI 版本和 `X-GitHub-Api-Version` 在两次发布之间会过时，所以默认跟随真实的 Copilot CLI。

- 版本号 npm 上就有，API 版本却没有任何公开接口给出，只写在 CLI 的原生模块里。所以由仓库里的定时工作流（`.github/workflows/client-identity.yml`）集中提取、实测、发布，各实例每天去取。
- **工作流**：每天一次，分三个作业。`check`（只读仓库，`persist-credentials: false`，持有冒烟测试的机密）先用 `git ls-remote --exit-code` 查分支 `client-identity`（退出码 2 才算不存在，其他错误让作业失败），存在就取出已发布的文件；再读 npm 上 `@github/copilot` 的 `latest`。`latest` 的主版本只与内置的（`config.go` 的 `defUserAgent`）比较，不同时作业失败、什么都不发布：新的主版本要发布 comet（不与已发布的比较：新 comet 发布后，已发布文件仍是旧主版本，若也比较就永远发不出新主版本的身份；候选不得比已发布的旧，跨主版本前进是允许的）。`latest` 比已发布的 `cli_version` 旧（dist-tag 回退）时记一条 `::notice::` 就结束，作业成功，每周一的金丝雀也跳过；只有带 `force: true` 的手动运行仍做完整的一轮，对象换成已发布的 `cli_version`（提取、实测已发布的那个版本）；等于已发布的时也到此为止（npm 的版本不可变，同一版本不会变），不下载、不测试、不提交。版本变了才做完整的一轮；另外每周一的定时运行和带 `force: true` 的手动运行即使版本没变也做完整的一轮，当作金丝雀，成功时照样提交（只有 `verified_at` 变）。完整的一轮：`scripts/client_identity.py` 下载 `@github/copilot-linux-x64` 的包（约 178 MB，校验 npm 给的 sha512 integrity；清单不是 JSON 对象时干净地报错），从 Node SEA 可执行文件 `package/copilot` 里取出资源 `copilot.tgz`（文件里最后一次出现这个名字处，后跟 8 字节小端长度和那么多字节的 gzip tar），在其中的 `package/prebuilds/linux-x64/runtime.node` 里按大小写匹配 `X-GitHub-Api-Version(\d{4}-\d{2}-\d{2})`，要求恰好一个值（小写的 `x-github-api-version2022-11-28` 是 GitHub REST 的，不算），并检查 `cli-main.js` 里仍有赋值给字符串字面量 `copilot-developer-cli` 的地方（`="…"`、`='…'` 或反引号都认，`=` 两侧可有空格）、原生模块里仍有 UA 模板片段 `) term/`；版本须是不带前导零的纯 `X.Y.Z`，两个版本都不得比已发布的旧。全程只读字节、不执行包里的任何东西，成员只按名字读进脚本自己命名的文件。然后用 main 构建 comet，用候选身份固定启动（`COMET_USER_AGENT` 由内置模板换上候选版本、`COMET_API_VERSION`、`COMET_INTEGRATION_ID`，关掉自动更新和更新检查），由 `scripts/client-identity-smoke.sh` 用仓库机密 `COPILOT_SMOKE_TOKEN`（有 Copilot 权限的 GitHub token，像普通客户端一样放在 `Authorization: Bearer`，Gemini 用 `x-goog-api-key`）只用便宜模型发小请求（`max_tokens` 默认 1024）：`/v1/models`；chat completions 与 responses 的非流和流，各用候选 `gemini-4-hydrogen`、`gpt-6-luna` 里第一个在 `/v1/models` 的目录行列出该端点的模型（chat 先试 `gemini-4-hydrogen`，responses 先试 `gpt-6-luna`；目录行没有 `supported_endpoints` 的也算，comet 也放行这种模型）；Gemini 的 `generateContent` 与 `streamGenerateContent`（`gemini-4-hydrogen`，须列出 `/chat/completions`）；`/v1/messages` 只在候选模型的目录行明确列出 `/v1/messages` 时测（comet 拒绝目录里不走该端点的模型），否则记为跳过。Claude 模型一律不用，环境变量指定的也拒绝。目录行的 `capabilities.supports.reasoning_effort` 列出 `minimal` 或 `low` 时请求最低的那一档（chat 的 `reasoning_effort`、responses 的 `reasoning.effort`、Gemini 的 `thinkingConfig.thinkingLevel: low`），没列出就不发这个字段。通过的条件：HTTP 200，结尾完整（chat 有 `finish_reason`，流还要有 `[DONE]`；responses 的 `status` 或流事件是 `completed` 或 `incomplete`；Gemini 的 `finishReason` 是 `STOP` 或 `MAX_TOKENS`；messages 有 `stop_reason` / `message_stop`），`/stats` 的 `attempts` 只有 `ok`（被 comet 重试掉的上游 4xx 也算失败），日志里没有 4xx；结尾完整但没有文本只记 `WARN`，不算失败。退出码：0 通过；1 身份或请求失败；2 准备阶段的问题（参数、没有 token、comet 起不来、测试模型不在 `/v1/models` 里，后者记为 `MISSING`「test model missing」），与身份无关，工作流在摘要和错误里也这样说。通过后 `check` 把 `{cli_version, api_version, integration_id, package_sha512, tested_with_comet, verified_at}` 作为作业输出交给 `publish`；`publish`（只看 `check` 的输出 `publish == 'true'`，可写仓库，拿不到机密）先用 `jq -e` 校验交来的 JSON（`cli_version`、`api_version`、`integration_id` 须是非空字符串，否则失败），再把它作为 `client-identity.json` 提交到孤立分支 `client-identity`（只有这一个文件，作者 `github-actions[bot]`，用 `git commit-tree` 直接建提交，父提交是 `check` 看到的那个，分支在此期间动过就推送失败），推送成功才在摘要里写「Published」；推送失败（分支动过或没有权限）与前面的取回、校验失败在摘要里分开说明。三个作业都只在 `github.repository == 'comet-proxy/comet'` 时运行，fork 里不跑。冒烟测试不通过时不发布、作业失败，并用已发布的身份再测一遍，在作业摘要里说明是候选身份的问题还是 Copilot / token 的问题。机密缺失时同样失败、不发布。每次完整运行都上传报告（提取结果、每个请求的结果、comet 日志）作为产物，保留 14 天；token 不进 comet 的环境、不进命令行（curl 从文件读头），报告里出现就清掉并判失败。第三个作业 `keepalive`（权限只有 `actions: write`）每次运行都用 REST API（`PUT repos/{repo}/actions/workflows/client-identity.yml/enable`）重新启用这个工作流，以重置 GitHub 在仓库 60 天无活动后停用定时任务的计时：往 `client-identity` 这种非默认分支提交不一定算仓库活动。
- **comet 一侧**：启动约 30 秒后一次，之后每 24 小时（带抖动）：先读共享目录（见下文「共享」），再取身份文件（`COMET_CLIENT_IDENTITY_URL`）。15 秒超时，走 `HTTPS_PROXY`，响应最多读 64 KiB。文件的 `integration_id` 先查：没有就算不合格；与内置的 `copilot-developer-cli` 不同时整个文件都不采用（其他字段再怪也一样），不算失败、不去问 npm，每个进程只记一次警告（远端给的值截短后才写进日志）：换 integration id 意味着 CLI 改了自我标识方式，需要发布 comet。文件不合格（不是 JSON、过大、`cli_version` 不是不带前导零的纯 `X.Y.Z` 或主版本与内置的不同、`api_version` 不是合法的 `YYYY-MM-DD` 或比当前时间晚两天以上）或取不到时，记一行 `client identity check failed`（带连续失败次数 `failures`），什么都不变。**身份文件说了算**：合格时两个值直接采用，比正在用的旧也采用（工作流那边回滚一个身份，各实例就跟着回滚），但不低于内置值（低于时用内置值，来源记为 `default`），固定的值不动；两个值在一次原子存储里一起换上（`clientUA` 同时装着 UA、版本、API 版本和各自的来源，请求路径上 `buildHeaders` 只 load 一次，所以一个请求不会拿到一个身份的 UA 和另一个身份的 API 版本）。文件的 `verified_at` 早于 21 天（或没有、读不懂）时照样采用，但记一行 `client identity is stale`（工作流可能停了），每个进程只记一次，直到又拿到新鲜的文件。**npm 只是最后的退路**：npm 给的版本没有经过冒烟测试，所以只有身份文件连续 7 次（7 天）检查失败时才去查 `/-/package/@github/copilot/dist-tags` 的 `latest`（失败那行带 `fallback=npm`），而且只更新 UA 的版本号（npm 给不出 API 版本），只前进、只在内置主版本内；计数只在内存里，任何一次成功取到文件（包括 integration id 不同的文件）就清零，下一个合格的文件照样说了算（包括比 npm 给的旧）。身份文件关掉时 npm 就是来源，每天查。
- **固定**：`COMET_USER_AGENT` 固定 UA，`COMET_API_VERSION` 固定 API 版本，两者互不影响（UA 固定时 API 版本仍可从身份文件更新，反之亦然）；`COMET_CLIENT_AUTOUPDATE=0` 两者都用内置值、不发任何检查请求。自定义的 `COMET_INTEGRATION_ID`（不是 `copilot-developer-cli`）等于 `COMET_CLIENT_AUTOUPDATE=0`：发布的身份是用默认 integration id 测过的 CLI 身份，不适用于别的客户端，所以不取文件、不问 npm、不读共享目录、不记日志。身份文件关掉（`COMET_CLIENT_IDENTITY_URL=off`）时 API 版本不再更新，UA 只跟 npm。
- **共享**：有 `COMET_SHARED_DIR` 时，学到的值连同来源写进其中的 `client-identity.json`（`{"cli_version","api_version","source"}`，`source` 是 `identity` 或 `npm`；在 `.lock` 下读、写临时文件再 rename，读不懂的文件被替换）。取到合格的身份文件时原样写入文件里的两个值，`source: "identity"`（不与已有的比较，所以兄弟实例也跟着回滚）；npm 退路学到的版本写成 `{"cli_version","source":"npm"}`，只覆盖更旧的 npm 版本或读不懂的文件，从不覆盖 `identity` 来源的值，不合格的值不会写入。固定值不写。重启的实例和另一个实例启动时就读它，各实例每次检查前也先读它，读到的值同样要通过上面的校验：`identity` 来源的值像身份文件本身一样采用（比正在用的旧也采用，不低于内置值，固定的值不动），但每个内容只采用一次：实例记着最近采用过的身份文件的值（不论来自共享目录还是自己取到的文件），共享文件里的内容与之相同时不再采用。所以兄弟写下的新值或回滚，身份文件取不到的实例照样跟上；而内容没变时，取文件失败的那天既不把 npm 推前的版本拉回共享文件里的值（npm 同时也失败时，这个旧值就会被存下、记日志，第二天又被 npm 推前），`/stats` 的来源也不会从 `identity` 变成 `shared`。这不是说共享的 `identity` 值对每个实例都是最终结果：一次检查里先采用共享目录，再取身份文件、取到就以文件为准；npm 退路中的实例在同一次检查里还会问 npm，npm 给的版本比共享的新时 UA 版本当场又被推前（API 版本不动），所以兄弟的回滚对它只落到 npm 允许的位置。`npm` 来源（没有 `source` 字段的文件也算）只有自己也会去问 npm 的实例才采用（身份文件关掉，或已连续 7 次检查失败），只前进、只更新 UA 版本：身份文件取得到的实例不用未经实测的版本。一次检查的结果（共享目录、身份文件、npm）在一次原子存储里换上，中间状态不会被请求用到、也不记日志。读不懂或超过 4 KiB 的文件当作没有。
- 版本变化时记一行 `client version`，API 版本变化时记一行 `api version`（`old`、`new`、`source`；`source` 与 `/stats` 的一致，低于内置值而用内置值时是 `default`）。`/stats` 的 `client` 给出当前 UA、版本、API 版本和各自的来源（`default`、`env`、`identity`、`auto`（npm）、`shared`）。整个 UA 的其他部分和 `Copilot-Integration-Id` 不跟着变；GitHub 一侧的身份（上表 `COMET_EDITOR_VERSION` 等四项）不自动更新。

---

## 9. 仓库、测试、CI、发布、部署

### 9.1 包结构

采用单个 `main` 包，放在 `cmd/comet/`，不用 `internal/...`。理由：没有库的使用者；分包只会为了跨包访问而导出一堆本应私有的类型，各部分还共用缓冲池、预算、日志钩子等包级状态。放进 `cmd/comet/` 而不是仓库根目录，是为了让根目录只留文档、部署和脚本。从源码安装：`go install github.com/comet-proxy/comet/cmd/comet@latest`；在仓库里构建：`go build ./cmd/comet`。

```
comet/
  go.mod                  # module 声明与 go 1.25，没有 require
  cmd/comet/              # 全部 Go 源码、测试与 testdata/（单个 main 包）
    main.go                 # 子命令分发、监听、信号、优雅退出（drain）、socket 激活、sd_notify
    swap.go update.go       # comet swap（双实例交接）、comet update（自更新）与启动时的更新检查，见 9.9
    sdlisten_linux.go sdlisten_other.go  # systemd 传入 socket 的监听器（共享描述保持非阻塞；Linux 以外用 net.FileListener），见 9.9
    capture.go              # 失败请求抽样，见 12.8
    logfile.go              # COMET_LOG_FILE：按大小轮转的日志文件，SIGHUP 重新打开
    config.go               # Config 结构，环境变量与标志解析，配置告警（第 8 节）
    server.go               # 路由、并发上限（enter、leave，见 6.5）、错误输出
    clienterr.go            # 交给客户端的错误文本：固定措辞，不带地址和路径，见 2.5
    proxy.go                # handleGenerate（转发之前的工作在 prepareGenerate）、dispatch、attempt、同账号重试
    upconns.go              # 请求分摊到几条上游连接；判断连接断了（重发用），见 6.3、4.4
    headers.go              # 上游请求头
    clientver.go            # Copilot CLI 版本自动跟随，见 8.5
    body.go                 # scanRequest、各项改写、会话键、initiator
    jsonscan.go             # 字节级 JSON 扫描原语与片段拼接
    inplace.go              # 就地改写请求体（补空格、用前面的 64 字节空位；缩短很多时在同一缓冲内压缩），见 5.3
    markers.go              # 标记扫描：图片、不支持的内容块、附件三个预筛合成一遍；附件预筛的文件块标记 mkFile，见 6.8
    topmarks.go             # scanTopMarks：标记扫描并进 scanRequest 的顶层扫描，请求体只读一遍，见 6.8
    attach.go docx.go       # 附件转文本（各入口共用）；Word .docx 转纯文本
    ctxlimit.go             # 超长上下文报错改写成各协议的报错（COMET_CONTEXT_ERRORS）与本地预检
    earlycommit.go          # 流式请求的提前提交（COMET_STREAM_EARLY_COMMIT）
    images.go imgtool.go imgtool_unix.go imgtool_linux.go imgtool_bsd.go imgtool_other.go  # 缩图、裁旧图、坏图清洗；djpeg / cjpeg 子进程（只在 unix 上）
    imgshared.go            # 实例间共享的缩图结果（COMET_SHARED_DIR 下的 img/）
    imagesapi.go            # /v1/images/* 透传
    media.go svg.go         # Gemini 入口的 fileData 下载与视频抽帧；SVG 转文本或渲染
    search.go               # 模拟联网搜索（COMET_WEB_SEARCH）
    modelid.go              # 模型名规范化与别名表
    stream.go               # relay、保活、空闲超时、尾窗口、item id 固定、流结束的识别（endWatch）
    chatfix.go              # chat：合并 Claude 的多 choice、重编工具调用 index
    sharedcache.go          # 实例间共享的凭据与模型目录（按 token 加密）
    flock_unix.go flock_other.go  # 共享目录的锁：有上限的等待与跳过；没有 flock 的平台不加锁，见 9.10
    watchdog.go             # systemd watchdog 自检
    ghuser.go               # /copilot_internal/user 透传
    account.go              # account、凭据交换与刷新、githubClient
    clients.go              # 客户端 token 到账号的缓存、admit、每账号目录加载、maintain，见第 4 节
    models.go               # 单个账号的模型目录与 /v1/models；相同的列表在账号间共用一份，见 4.2
    count.go                # count_tokens 本地估算
    stats.go                # 计数器、/healthz、/stats、访问日志
    metrics.go              # /metrics（Prometheus 文本格式），见 7.3
    runtimestats.go         # /stats 的 runtime 一节（runtime/metrics，采样保留 1 秒），见 7.2
    fds_linux.go fds_other.go  # 打开的文件描述符数，只在 Linux 上数
    bufpool.go              # 分级缓冲池、bodyBuf、预算
    gemini.go gemini_req.go gemini_schema.go gemini_resp.go  # 第 11 节：Gemini 兼容层
    gemini_limits.go        # Gemini 请求翻译前的计数与上限，见 11.13
    gemini_toolcache.go     # 按 tools 的字节缓存工具的翻译与计数，见 11.14
    *_test.go
    fakeupstream_test.go    # 假 GitHub 与假 Copilot
    h2body_test.go          # 假上游走 TLS 加 HTTP/2：打开着的流不占请求体与预算、各种重发的字节、各种结束方式之后预算归零，见 6.2
    bodyreader_test.go      # body reader 读完即放、提前关、并发关；sends 关掉被丢下的重放
    keepalive_test.go       # 保活按客户端收到字节的时间计、空闲超时按上游读取计；事件边界、最后一个事件之后、第一个保活、卡住的写，见 5.6、11.9
    firstcheck_gaps_test.go # 首次检查（4.1）：检查失败后 30 秒内的洪水、/copilot_internal/user 的单飞与验证、降级；ghSim 是可设状态码、可扣住调用的假 GitHub
    firstcheck_demote_test.go # 首次检查（4.1）：被拒的 token 不因 GitHub 5xx 的刷新重新算作已验证
    firstcheck_cred_test.go # credential 自己的首次检查名额、noteVerdict 的状态转换
    bench_test.go
    gemini_limits_test.go   # 11.13 的计数、上限、工作量与线性循环
    gemini_large_test.go    # 长会话与大 schema 的请求翻译得与不受 11.13 的上限影响的参照逐字相同（参照记录的哈希）
    gemini_toolcache_test.go toolcache_bench_test.go  # 11.14：用不用缓存的译文逐字相同（含上限）、上界与淘汰、并发；BenchmarkGeminiTools
    runtimestats_test.go    # 7.2 的 runtime 一节：与 MemStats 一致、不停世界、采样保留；BenchmarkServeStats
    metrics_test.go         # 7.3：严格的格式解析、与 /stats 逐项同值、不停世界、与 /stats 共用采样；BenchmarkServeMetrics
    clienterr_test.go       # 2.5：连不上 Copilot 或 GitHub 时应答里没有地址，日志里有；GitHub 的状态码照给
    config_env_test.go      # 第 8 节：坏值用默认值并告警、未知与停用的 COMET_ 名字、TestEnvNamesKnown
    acctconc_test.go        # 6.5：每账号并发上限在各协议上的 429、名额归还、先于全局名额、淘汰不动在途账号、TestSemOnlyInEnter
    fds_linux_test.go       # 打开的描述符数与 /proc/self/fd 的项一致，描述符用完时也数得出
    sdlisten_linux_test.go  # TestSDListener：别的进程把共享描述切成阻塞时，监听器照常 accept 和关闭，见 9.9
    markers_test.go markers_bench_test.go  # 标记扫描与逐字保留的三个独立预筛（参照实现）的比对；BenchmarkScanRequestReal 等，见 6.7、6.8
    topmarks_test.go        # scanTopMarks 与 scanTopEnds 加 scanMarks、scanRequest 与参照实现的比对，见 6.8
    topmarks_ref_test.go    # 参照实现 prevScanRequest：先 scanTopEnds、再单独一遍标记扫描的 scanRequest
    topmarks_attach_test.go # 带附件组的 scanTopMarks 与 scanMarks 的比对，markEnd 的穷举检查
    prepare_ref_test.go     # 参照实现 prevPrepareGenerate：附件预筛在 scanRequest 之前的 handleGenerate 中段
    prepare_equiv_test.go   # prepareGenerate 与 prevPrepareGenerate 的比对，见 6.8
    attachgate_test.go      # 文件块标记 mkFile：findAttachments 找到的块都有它；各种块的写法上与 prevPrepareGenerate 比对，见 6.8
    scanparts_bench_test.go # BenchmarkScanRequestParts：顶层扫描、标记扫描、合成的一遍分开量
    prepare_bench_test.go   # BenchmarkScanRequestAttach、BenchmarkPrepareReal：合成的一遍与参照实现的顺序在同一个二进制里比
  deploy/
    comet.service
    comet@.service        # 双实例模板，见 9.9
    comet.socket
    comet.env.example
    Dockerfile
  docs/
    configuration.md configuration.zh-CN.md  # 全部环境变量与可选功能
  install.sh              # 安装与升级（systemd 单元、双实例、swap），见 9.9
  scripts/soak.sh
  scripts/qgo.sh                    # 共用开发机上排队运行 go 命令
  scripts/changelog-section.sh      # 取出 CHANGELOG.md 里一个版本的小节，发布时作正文，见 9.6
  staticcheck.conf                  # staticcheck 的设置，见 9.4
  scripts/client_identity.py        # 从 CLI 的 npm 包提取客户端身份，见 8.5
  scripts/test_client_identity.py   # 它的单元测试（合成的包，不联网）
  scripts/client-identity-smoke.sh  # 用一个身份对真实 Copilot 做冒烟测试
  .github/workflows/ci.yml
  .github/workflows/release.yml
  .github/workflows/weekly.yml           # 每周：全部检查、govulncheck、模糊测试，见 9.4
  .github/workflows/client-identity.yml  # 每天发布客户端身份到 client-identity 分支
  README.md
  README.zh-CN.md
  CHANGELOG.md            # 各版本的变更，Keep a Changelog 格式
  CHANGELOG.zh-CN.md
  CLAUDE.md
  DESIGN.md
  LICENSE
```

### 9.2 `count_tokens` 的估算（`count.go`）

- 遍历请求体里的字符串值（`system`、消息文本、工具声明、工具调用参数），不计 JSON 结构字符。
- ASCII 文本按每 4 字节一个 token，非 ASCII 按每个字符一个 token；每条消息加 4；每张图片按固定值。
- 返回 `{"input_tokens": N}`。README 里写明这是估算值，用途是让 Claude Code 的上下文管理能工作。
- 读请求体失败时，两个计数入口（`handleCount`、`handleGeminiCount`）与生成类入口一样回应（`writeReadError`）：超过单个上限回 413，申请不到预算额度回 503 并带 `Retry-After: 5`，其余回 400。

### 9.3 测试策略

全部用标准库的 `testing` 与 `httptest`，不联网。

`fakeupstream_test.go` 提供一个可编排的假上游，同时扮演 GitHub 和 Copilot：
- `/copilot_internal/v2/token`、`/copilot_internal/user`。
- `/models`（带 `supported_endpoints`）、`/chat/completions`、`/responses`、`/v1/messages`、`/embeddings`。
- 每个 token 可设置一个响应脚本：状态码序列、`Retry-After`、响应头延迟、SSE 分块与块间延迟、中途断流、扣住流直到测试放行、流中途重置。
- 也能走 TLS 加 HTTP/2（`h2body_test.go` 的 `newH2Harness`），和 Copilot 一样。只走 HTTP/1.1 时，HTTP/2 才有的请求体生命周期问题测不出来（6.2）。
- 记录收到的每个请求的头和体，供断言。

必须覆盖的用例：

| 领域 | 用例 |
|---|---|
| 凭据 | OAuth 走交换；PAT 不走交换且用 `userInfo` 的 `endpoints.api`；交换 404 回客户端 401；并发请求只交换一次；到期前刷新；纯文本错误体不被当成 JSON 错误 |
| 请求头 | 两种凭据都带 CLI 身份；三个 id 同值；客户端发的值优先；客户端凭据头不转发；白名单之外的头不转发 |
| 请求体 | 模型改名后其余字节逐字不变（就地改名时新值后面补空格，补足原片段长度，见 5.3）；就地改写的结果等于把短于片段的 `rep` 补空格后再 `applyEdits` 的结果，拒绝时缓冲不变（`inplace_test.go`）；就地压缩的结果与 `applyEdits` 逐字节相同，裁图、剔除大块内容后发往上游的字节与拷贝时一样（`compact_test.go`、`compact_e2e_test.go`）；`stop` 字符串变列表；无 `tools` 时删 `tool_choice`；不支持的块被剔除；三种协议的 initiator 判定；vision 标记；无改写时发出的就是原字节 |
| 扫描器 | 转义引号、嵌套、重复键、截断输入、超深嵌套；`FuzzScanTop` 与 `encoding/json` 的结果比对 |
| 标记扫描 | `scanMarks` 与参照实现的三个独立预筛对每种 `want` 结果相同（`markers_test.go`）；`scanTopMarks` 与 `scanTopEnds` 加 `scanMarks` 结果相同，`scanRequest` 与参照实现 `prevScanRequest` 填出的 `reqInfo` 相同（`topmarks_test.go`，参照在 `topmarks_ref_test.go`）；带附件组时同样比对，`markNext`、`markEnd` 的筛选对全部字节组合不漏（`topmarks_attach_test.go`）；模糊测试 `FuzzScanTopMarks`、`FuzzScanTopMarksAttach`；分开量的基准在 `scanparts_bench_test.go`（见 6.7、6.8） |
| 附件预筛的顺序 | `prepareGenerate` 与参照实现 `prevPrepareGenerate`（`prepare_ref_test.go`，附件预筛在 `scanRequest` 之前）在五个端点、五种配置下逐项相同：`reqInfo`（除了 `mkFile` 带来的、逐位核对的差别）、发往上游的字节、缓冲、错误回应、访问日志项、计数器、日志行，含真实 .docx 的转换与失败、`scanRequest` 拒绝的请求体；走完整的 `ServeHTTP` 时上游收到的字节和头相同（`prepare_equiv_test.go`，见 6.8） |
| 文件块标记 | `findAttachments` 找到块的请求体都有 `mkFile` 的标记：43 种块的写法（转义、空白、键的顺序、重复的键）、随机改写、变异、随机 JSON，模糊测试 `FuzzFileMarkCoversAttachments`；这些写法上整条流水线与参照实现相同；基准与 Claude Code 形状的请求体上没有这组标记（`attachgate_test.go`，见 6.8） |
| 热路径守卫 | 整遍扫描与解码的调用都带 `// bodyscan:` 注释且 `hot` 的数量等于预算；各类请求的分配量不超过请求体的给定比例（见 6.8） |
| 客户端账号 | 每个客户端的请求带的是它自己的 token；同一 token 共用一个账号、不同 token 不共用；非 GitHub 前缀的值不建账号；缓存不超过上限；`sweep` 丢弃空闲账号但不动在途的；目录里没有的模型回 404；淘汰先挑未验证的账号，有空闲的未验证账号时不动已验证的（`clients_evict_test.go`） |
| 首次检查 | 同时最多 4 个到达 GitHub，其余等待后回 503 和 `Retry-After: 5`，各协议形状正确；名额空出后等待的请求继续；已验证的 token 在名额全满时照常通过；同一新 token 的并发请求只查一次且不被拒；检查中的账号不被淘汰；`/copilot_internal/user` 对未验证账号占名额、对已验证账号不占；客户端断开后不再等，用不带请求体的 GET 测，因为 net/http 要等请求体读完才察觉客户端断开（`firstcheck_test.go`）。第一次检查因 5xx、断连、超时失败后，30 秒内大量未验证 token 的请求：同时到达 GitHub 的不超过 4 个，其余等待后回 503（各协议形状、日志、计数），不用凭据的请求不问 GitHub，已验证的 token 始终照常；同一 token 的并发请求一次只问一次 GitHub；`/copilot_internal/user` 对同一新 token 的并发调用一次只有一个到达 GitHub，200 之后不再占名额、淘汰时与已验证的一组，401 照旧拒绝并退避；经它验证、后来被换 token 拒绝的账号降级；拉成功过目录、后来在处理函数里换 token 被拒的账号立即降级（`firstcheck_gaps_test.go`）。被拒的账号遇到 GitHub 502 的后台刷新仍是被拒、未验证，GitHub 重新接受后才恢复（`firstcheck_demote_test.go`）。`credential` 在名额全满时对未验证账号回 `errCheckBusy` 而不问 GitHub，后台刷新与已验证账号不占名额，名额在 GitHub 回答后归还；`noteVerdict` 的状态转换（`firstcheck_cred_test.go`） |
| 共享目录 | 另一个实例拿着锁卡住时：更新等到上限就放弃，什么都不写；跳过期间只试一次、不等（允许的等待再长也一样）；被拒的凭据照删；等待中持锁方放手时，更新拿到锁照常写、不计数；跳过期间锁空出来就照常写，跳过随之结束；同一进程里排在超时者后面的调用只试一次；同一进程的大量更新同时到达时全部写成、没有超时；`unlock` 重复调用不放掉别人此后拿到的锁和轮次；客户端身份同样不写；新 token 的请求照常回答，凭据和目录留在内存里，共享目录里什么都没写（`flock_unix_test.go`，用另一个打开文件描述持锁）。两个实例同时扫缩图目录（一个列完目录，另一个先删完）时，按字节数和按文件数的上限都只删掉超出的最旧条目（`imgshared_test.go`） |
| 重试 | 402、429、5xx 原样返回不重试；400 不重试且原样返回；响应头写出后断流不重试；OAuth 的 401 同账号重换一次；旧 reasoning 的 401 剥离后重发一次 |
| 请求体生命周期 | 上游走 HTTP/2 时，12 条打开着、还在回答的流不占预算，每条流占的堆不超过 512 KiB（HTTP/1.1 同样）；GOAWAY 后 Transport 用 `GetBody` 的重放、重换 token 后的重发与原请求逐字节相同，剥离 reasoning、清洗图片的重发是改过的字节，应答期间预算都为 0；上游先回 2xx、请求体还卡在流控上时，被应答的那个 reader 留着字节和额度，上游后来收到的字节与原请求相同；正常结束、客户端中途断开、上游中途重置、上游报错之后预算归零；被丢下的重放不占预算；reader 读完即放、`Close` 幂等、与读并发时不读已归还的缓冲（`h2body_test.go`、`bodyreader_test.go`） |
| 流 | 字节级逐字透传；保活只出现在事件边界（透传写出半个事件后不发，行过滤器扣住半行时照发）；空闲超时断开；上游持续发翻译后不产生输出的字节时，客户端每个保活周期收到一个保活且不被空闲超时切断，上游完全安静时保活照发、空闲超时照样断开；最后一个事件之后不再有保活；第一个保活在客户端上次收到字节之后满一个周期时发（`relay` 接在上一轮或提前提交之后、`withPings`）；一次卡住的写返回后不立即补保活；保活周期长于空闲超时、保活关闭时的行为；`relay` 返回后定时器不再写（`keepalive_test.go`、`regress_test.go`）；客户端断开后上游请求被取消；慢客户端不造成无界积压。流的结束（5.8）：三种协议在马上关、只有注释、delta 后 EOF、delta 后重置、空闲超时、断在 data 行中间、断在一行之后，响应头已发、留着、提前提交三种情况下，客户端收到的字节逐字节等于上游的字节加分隔加错误事件（chat 与 Responses 断在 data 行中间时半行不送，Responses 的错误用流里的 response id），留着且一个字节都没发时是 502 / 504 和协议的错误体，`stream_cuts` 按原因计一次；以最后一个事件结束的各种写法（`event:` 行或只有 data、`type` 在前、在中间或在后、冒号后有空格、长于一次读取的快照、跨读取切开、缺结尾空行或最后的换行、上游自己的各种写法的错误事件）原样透传、不计截断；`endWatch` 在随机切块上结论不变、不分配；留着的响应头从请求起算，在保活该发时、开着提前提交时不晚于提前提交时单独发出，不带保活；响应头留着时客户端走了记 499，写失败过或客户端走了不再写、不计截断；截断记在访问日志的 `cut=`、`/stats` 与 `/metrics` 里（`streamend_test.go`、`endwatch_test.go`） |
| 凭据提取 | 三种写法都能取到 GitHub token；没有 GitHub token 回 401；GitHub 拒绝 token 回 401 |
| 泄漏检查 | 测试期间捕获全部日志输出与 `/stats`，断言不含任何测试 token 的子串 |

时间相关的逻辑通过注入的 `now func() time.Time` 测试，不 `sleep`。

### 9.4 CI（`.github/workflows/ci.yml`、`weekly.yml`）

- 触发：任何分支的 push、pull request，以及 `workflow_call`：发布（9.6）和每周的运行通过它跑同一批检查，检查的清单只在 `ci.yml` 里有一份。标签的 push 不直接触发它（由 `release.yml` 调用），所以一个 `v*` 标签不会被检查两遍。
- 步骤：`git grep` 检查仓库里（`_test.go` 除外）没有像 GitHub token 的字符串；`shellcheck`（`install.sh` 按 POSIX sh，以及 `scripts/*.sh`）；`python3 -m unittest`（`scripts/test_*.py`）；`gofmt -l` 无输出；`go vet ./...`；`staticcheck`（`go run` 固定的版本，不进 `go.mod`；`staticcheck.conf` 关掉 ST1013，因为 comet 的状态码一律写数字）；`go test ./...`；`go test -race ./...`；`go test -run=^$ -bench=. -benchtime=1x ./...`（只确认基准能跑）。
- 构建矩阵：`linux` 与 `darwin`，各 `amd64` 与 `arm64`，`CGO_ENABLED=0 go build -trimpath`。
- 静态链接守卫：linux 构建后用 `file` 断言产物是 statically linked。
- `govulncheck` 不在每次 push 时跑：标准库新公布一条漏洞会让所有分支同时变红。调用方传 `govulncheck: true` 时才跑，即发布和每周的运行。
- `weekly.yml`（每周一，也可手动触发）：在 main 上跑上面全部检查加 `govulncheck`，所以新的漏洞公告或新的稳定版 Go 带来的问题不用等到有人 push 才发现；另外把每个 `Fuzz*` 目标各模糊测试 30 秒（每次 push 的 CI 只跑它们的种子语料）。失败的输入作为 `fuzz-crashers` 产物上传，加进 `testdata/fuzz/` 就成了种子。仓库 60 天没有活动时 GitHub 会停掉定时运行。
- 所有工作流里的 action 都按提交 SHA 固定，版本号写在行尾注释里；Go 版本用 `stable`。检出时不保留凭据（`persist-credentials: false`），顶层权限只读。

### 9.5 客户端身份（`.github/workflows/client-identity.yml`）

见 8.5。维护者要知道这几件事：仓库需要机密 `COPILOT_SMOKE_TOKEN`（有 Copilot 权限的 GitHub token；没有它工作流在版本变化或每周金丝雀时失败，什么都不发布）；分支 `client-identity` 由这个工作流写，平时不要手动改，也不要给它加会挡住 `github-actions[bot]` 推送的保护规则。工作流失败时先看 `check` 作业的摘要：它说明是候选身份的问题、Copilot / token 的问题，还是与身份无关的准备问题（比如测试模型不在 `/v1/models` 里，这时改脚本里的候选模型，或在工作流的冒烟测试步骤里设 `SMOKE_CHAT_MODEL` 等）。新的主版本让工作流失败，要发布 comet。回滚一个有问题的身份：先在 Actions 里停用这个工作流（否则它下次运行时发现 npm 的 `latest` 与已发布的不同，又会测试并发布新的），再在 `client-identity` 分支上手动提交较旧的 `client-identity.json`，其中的 `verified_at` 要改成提交时的时间（RFC 3339 UTC，如 `2026-12-09T05:17:00Z`）：照抄旧文件的旧时间会让各实例记 `client identity is stale`；各实例下次检查时跟随（身份文件说了算，但不低于内置值），共享目录也随之改写。问题解决后重新启用工作流。npm 的 `latest` 比已发布的旧（dist-tag 回退）期间，定时运行和每周金丝雀都直接结束、不测试；要确认已发布的身份仍然可用，手动运行并勾选 `force`，它会提取并实测已发布的版本，通过时照样提交（只有 `verified_at` 变）。

### 9.6 发布（`.github/workflows/release.yml`）

不用 goreleaser。打 `v*` 标签时触发，四个作业：

- `notes`：`scripts/changelog-section.sh` 取出 `CHANGELOG.md` 里这个版本的小节（`## [X.Y.Z] - 日期` 到下一个 `## ` 或文末的链接定义之间），文末有这个版本的比较链接时附上一行 `**Full Changelog**`。没有这个小节或小节为空时几秒内失败，什么都不发布。
- `checks`：与 `notes` 同时开始，对打标签的那个提交跑 `ci.yml` 的全部检查加 `govulncheck`（9.4）。
- `build`：两者都通过后才开始。矩阵同 CI，每个目标执行下面的命令，连同 `README.md`、`LICENSE` 打成 `comet_<tag>_<os>_<arch>.tar.gz`，生成 `SHA256SUMS`；再检查 linux/amd64 的产物 `comet version` 报的就是这个标签（`comet update` 靠它判断装上的是不是要装的版本）。
- `publish`：唯一有 `contents: write` 的作业，不编译任何代码，只把 `build` 的产物用 `gh release create --verify-tag --notes-file` 发布，正文就是 `notes` 取出的那一节。

```sh
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$TAG" -o comet ./cmd/comet
```

打标签之前，先在 `CHANGELOG.md` 和 `CHANGELOG.zh-CN.md` 里把 `[Unreleased]` 的内容移进这个版本的小节（带日期），并更新文末的比较链接。发布失败时修好原因，重新打标签。

### 9.7 Dockerfile

两阶段：`golang` 镜像里构建，产物放进 `scratch`。

- 构建镜像用不固定版本的 `golang:alpine`，与 CI 和发布工作流的 `stable` 一致，始终是仍在维护、能收到安全修复的 Go（Go 只维护最新的两个大版本）。go.mod 里的 `go 1.25` 是能构建 comet 的最低版本，也决定 GODEBUG 的默认行为，换新工具链不改变这些默认值。版本号由构建参数 `VERSION` 传入。

- 运行阶段需要从构建阶段拷贝 CA 证书（`/etc/ssl/certs/ca-certificates.crt`），因为要访问 HTTPS 上游。
- 以非 root 的数字 UID（`65534:65534`）运行。
- 容器内默认 `COMET_LISTEN=0.0.0.0:8787`、`GOMEMLIMIT=384MiB`。
- 不需要卷，也不需要配任何 token 或 key：comet 不保存凭据，客户端各自带 GitHub token（见 2.4）。

### 9.8 systemd 与 socket 激活

- `main.go` 的 `listen` 函数：`LISTEN_PID` 等于自身 pid 且 `LISTEN_FDS` 大于等于 1 时，接管 fd 3；否则自己绑定 `COMET_LISTEN`。不需要任何 systemd 库。接管 fd 3 不用 `net.FileListener`，而用 `sdlisten_linux.go` 里的监听器，原因见 9.9 的「共享 socket 的非阻塞标志」。
- `comet.socket`：`ListenStream=127.0.0.1:8787`，`Backlog=4096`，`NoDelay=true`。
- `comet.service`（`install.sh --systemd --single`）：`DynamicUser=yes`、`User=comet`、`EnvironmentFile=-/etc/comet/comet.env`、`Environment=GOMEMLIMIT=384MiB`、`MemoryMax=512M`、`LimitNOFILE=65536`、`NonBlocking=yes`、`Restart=always`、`RestartSec=1`、`StartLimitIntervalSec=0`、`WatchdogSec=30s`、`TimeoutStopSec=75`、`StateDirectory=comet`、`RuntimeDirectory=comet` 与 `COMET_SHARED_DIR=/run/comet`（见 9.10），外加 `ProtectSystem=strict`、`NoNewPrivileges=yes` 等加固项。服务端没有 token 要提供。
- socket 激活的好处是重启期间监听 socket 由 systemd 持有，新连接排队而不是被拒绝。
- `Type=notify`：开始服务后发 `READY=1`，开始排空时发 `STOPPING=1`（`sdNotify`，往 `$NOTIFY_SOCKET` 写一个 unixgram 报文，十几行）。`systemctl start` 因此会等到真正能服务才返回，启动失败也能被发现。
- 优雅退出（`drain`）分三步：
  1. 关闭自己这份监听 fd。socket 还在 systemd（和另一个实例）手里，新连接排队或由别的实例处理，不会被拒绝。
  2. 最多 `COMET_DRAIN_IDLE`：每个响应都带 `Connection: close`（HTTP/2 下 Go 会改发 GOAWAY），让客户端自己弃用长连接。服务端直接关空闲连接会和正在复用它的客户端撞上，客户端报 "server closed idle connection"。用 `ConnState` 记录每个连接的状态，没有空闲连接时提前结束。comet 自己占端口（非 socket 激活）时这一步缩到 1 秒，因为这期间新连接会被拒绝。
  3. `Shutdown` 关掉剩下的空闲连接，等在途请求最多 `COMET_DRAIN_TIMEOUT`，然后强制关闭。
  - 这期间 `/healthz` 返回 503。

### 9.9 双实例与不中断升级

单实例重启时，新进程要等旧进程退出才启动。在途的推理流动辄几分钟，`COMET_DRAIN_TIMEOUT` 设短了会切断它们，设长了新请求就要排队那么久：实测单实例重启时，一路 15 秒的流让新请求等了 12.4 秒。所以默认部署是共用一个 socket 的两个实例，升级时换到另一对。

- `deploy/comet@.service`：模板单元，`Sockets=comet.socket`，所有实例共用同一个监听 socket。`COMET_DRAIN_IDLE=15s`、`COMET_DRAIN_TIMEOUT=10m`、`TimeoutStopSec=11min`，因为排空期间有别的实例服务，等多久都不影响新请求。`StateDirectory=comet-%i` 给每个实例一个可写目录；不用 `comet/%i`，因为在 `DynamicUser` 下它和 `comet.service` 的 `/var/lib/comet` 冲突，实例会因 `STATE_DIRECTORY: File exists` 起不来。
- `comet.socket` 需要 `Service=comet@a.service`（`install.sh` 写在 drop-in `/etc/systemd/system/comet.socket.d/instances.conf` 里）。它只在没有实例运行、又有连接进来时才用到。改了 drop-in 只需 `daemon-reload`，不用重启 socket。
- 默认两个实例同时运行（`install.sh --systemd`），见 9.10。实例成对使用：平时 `a`、`b`，升级时换到 `c`、`d`，下次再换回来。
- `comet swap`（swap.go）：找出正在运行的那一对，`systemctl start` 另一对的两个实例（Type=notify，两个都就绪才返回；失败则停掉新的一对，旧的继续服务），再 `systemctl stop --no-block` 旧的一对。命令一秒内返回，旧实例在后台排空。用另一对而不是逐个重启，是因为同一个单元在旧进程排空完之前起不了新进程，逐个重启会让命令阻塞到最长的流结束。旧实例还在排空时拒绝再次切换，因为 `systemctl start` 一个正在停止的单元会排队等它停完。最后 `enable` `a`、`b`，开机时起这两个（只启用了 `comet@a` 的部署也一样）。
- `comet update`（update.go）：解析 `/releases/latest` 的跳转得到版本号，下载安装包和 `SHA256SUMS` 并校验，解压出二进制，先在原目录写临时文件并执行一次 `version` 确认能跑，再 rename 覆盖正在运行的文件（运行中的进程持有旧 inode，不受影响）。如果有 `comet@` 实例在运行，接着执行 swap。`install.sh` 也在检测到实例运行时调用 `comet swap`；没有实例在运行时，它启用并启动 `a`、`b`，正在跑的 `comet.service` 在两个实例就绪后才停（`--no-block`，排空后退出），迁移没有空档（实测 1379 个请求 0 失败）。
- **共享 socket 的非阻塞标志**：两个实例和 systemd 共享同一个打开文件描述，`O_NONBLOCK` 属于这个描述，不属于某个进程。有两处会把它清掉：systemd 拉起实例时按单元的 `NonBlocking=` 设置标志，默认是清除，实例随后启动失败也一样清了；Go 的 `net.FileListener` 会调 `(*os.File).Fd()`，先把文件切成阻塞模式再 dup。描述变成阻塞后，正在服务的实例下一次 `accept4` 会阻塞在内核里，而不是停在 netpoller 上；排空时关闭监听要等这次 accept 返回，于是一直卡到下一个连接进来。所以一个实例启动失败，就会让另一个实例的监听变成阻塞，之后切换时它卡在退出阶段。对策：
  - 两个单元都设 `NonBlocking=yes`，systemd 拉起实例时设置标志；
  - `sdListener` 不调 `Fd()`：通过文件的 `RawConn` 等待可读（netpoller），每次 `accept4` 前再设一次 `O_NONBLOCK`，单元里没有 `NonBlocking=yes` 时也不会卡住。每个连接多一次 dup（`net.FileConn`），相对建连成本可以忽略。
  - 单元测试 `TestSDListener` 模拟别的进程把描述切成阻塞；同样的场景下 `net.FileListener` 关闭时会卡住。
- 实测（假上游，40 秒的流加每秒约 20 个新连接请求和一个长连接客户端）：流完整跑完，735 个短请求和 206 个长连接请求全部成功，长连接客户端收到一次 `Connection: close` 后重连；切换期间新请求最长等待 46 毫秒。

### 9.10 互相保活、自愈与共享缓存

- **两个实例同时运行**：共用一个监听 socket（同一个打开文件描述，不是 `SO_REUSEPORT`），两个进程都在 netpoller 上等它可读。内核通常把新连接交给最近等待的那个进程，实测 8 个新连接全落在 a 上，所以 b 是热备而不是均分负载。a 不再接连接（退出、崩溃、卡死、被 SIGSTOP）时，队列里的连接由 b 接走。代价是常驻两个进程：空闲约 2×14 MB，各自的内存上限不变。
- **自愈**：
  - 崩溃、OOM：`Restart=always`、`RestartSec=1`。`StartLimitIntervalSec=0` 去掉默认的「10 秒内 5 次就放弃」，否则连续失败后单元停在 failed，不再重启。
  - 卡死：`WatchdogSec=30s`。comet 每 10 秒（`WATCHDOG_USEC` 的三分之一）做一次自检（watchdog.go）：在一个超时内能拿到账号表的锁，并且处理器能回答 `/healthz`（排空中的 503 也算正常），通过才发 `WATCHDOG=1`。单独一个定时 goroutine 发心跳不够：处理器全卡在锁上时它照样跳。超时后 systemd 发 SIGABRT，Go 运行时把所有 goroutine 的栈写进日志，再由 `Restart=` 拉起。排空期间 watchdog 继续工作。
  - 实测（`WatchdogSec=6s` 的测试单元，持续压测）：`kill -9` a，1 秒后重启；`SIGSTOP` a，6 秒后 `Watchdog timeout`、SIGABRT、重启。期间 2116 个请求 0 失败。
- **共享缓存**（sharedcache.go，`COMET_SHARED_DIR`，单元里是 `/run/comet`）：
  - 内容：每个 token 一个文件，存 Copilot 凭据（Bearer、`endpoints.api`、刷新时间、是否走换 token）和 `/models` 的原始响应及其时间。凭据在仍然有效时直接用；模型目录在 `catalogTTL`（10 分钟）内直接用。用 `force` 重新获取（收到 401 之后）时跳过共享的凭据。GitHub 拒绝 token 时删除它的文件。
  - 加密：文件名是 `sha256("comet/shared/name\0"+token)`，内容用 `sha256("comet/shared/key\0"+token)` 作密钥的 AES-256-GCM 封装，文件名作附加数据。只有出示原 GitHub token 的请求才打得开，而 GitHub token 本身比文件里的一切都值钱，所以共享不增加泄露面。token 被直接当 Bearer 用时（PAT，以及默认情况下的 OAuth token），文件里的 Bearer 就是 GitHub token 本身，用由它自己派生的密钥加密；除此之外它不写入任何地方。
  - 写入：在 `.lock` 上取 `flock` 排他锁，读出、修改、写临时文件、rename；删除也取这把锁。不加锁时，同时写模型目录和刷新凭据会让一方把旧凭据写回去。读不取锁：每次写都是把完整的临时文件 rename 过去，读不到半个文件。
  - 等锁有上限（flock_unix.go）：请求路径上有三处写共享文件：刷新凭据（`account.credential`，持有账号的 `exch`，由 `admit`、`attempt`、`fetchModelRows` 调用）、收到 401 时的 `reauth`（同样持有 `exch`）、拉模型目录（`fetchModelRows`，首次加载时持有 `catMu`）；后台还有 `maintain` 的提前刷新（持有 `exch`）和客户端身份的每日检查（`storeShared`）。若阻塞地等 `flock`，另一个实例拿着锁卡住时（SIGSTOP、卡死到被 watchdog 杀掉之前），这些请求和排在同一个账号的 `exch`、`catMu` 后面的请求都会跟着卡住。所以同一进程里的调用按到达顺序轮流（每把锁一个容量为 1 的 channel，`turn`），轮到的那个用 `LOCK_NB` 轮询文件（间隔 1 ms 起翻倍，最长 20 ms，每次取间隔的一半到一倍半之间的随机值，两个实例的轮询不会一直撞在一起），排队加轮询最多等 2 秒（`sharedLockWait`）。轮流而不是每个调用各开一个文件各自轮询：各自轮询时大量并发的调用会互相饿着，一个饿着的调用就让整个进程 10 秒不写共享文件，日志里还当成兄弟卡住。等不到就这次不写：`update` 连 fn 都不调，客户端身份也不写，实例用内存里的凭据和目录，另一个实例自己去取；不加锁硬写的话，持锁的实例恢复后可能把它读到的旧条目盖回来。之后 10 秒（`sharedLockSkip`）内每次只试一次、不等：锁空着就照常拿到，跳过随之结束（兄弟恢复了或被杀掉了；跳过期间删除不排在兄弟的更新后面，被拒的凭据可能被写回来，`credential` 又把它当新鲜的用上、把 token 记成已验证，所以锁一空出来就结束跳过）；锁仍被占着就这次不写。所以兄弟一直卡着时，大约每 12 秒（2 秒等待加 10 秒跳过）有一次 2 秒的等待：这 2 秒里到达的调用排在等待者后面，它超时后各试一次就走，也就是要等完这 2 秒的剩余部分；排在同一个账号的 `exch`、`catMu` 后面的请求同样要等。排队时自己的 2 秒先到的调用也算超时，但不开始跳过：跳过只由轮到的那个决定。状态按锁文件记，同一进程里的共享缓存和客户端身份共用；跳过的截止时间用单调时钟。`unlock` 只生效一次，重复调用不会放掉此后别的调用拿到的锁或轮次；它先 `LOCK_UN` 再关文件，因为此刻 fork 出的子进程在 exec 之前也持有这个文件。删除被拒的凭据例外：等不到锁也照删，删除不会留下半个文件，与之交错的更新最多把条目写回去，和不删的结果一样。等超时计入 `/stats` 的 `shared_lock_timeouts`（每个等满的调用各计一次，一段卡住可能计多次），跳过期间试一次没拿到、不加锁继续的操作（没写的更新、照删的删除）计入 `shared_lock_skips`；一段超时开始时记一行 `shared lock timed out, going on without the shared files`，再拿到锁时记一行 `shared lock taken again`。锁文件打不开或文件系统不支持 `flock` 时，与没有 `flock` 的平台（flock_other.go）一样不加锁照常写。等锁不跟随请求的 context：2 秒的上限加跳过已经够用。
  - 缩图的共享目录（imgshared.go，`img/`）：每个实例在 `maintain` 里、写入累计超过上限的四分之一时也会 `sweep`：先删 1 小时没用的条目和残留的临时文件，再从最旧的删起，直到不超过 64 MiB 和 2048 个文件。两个实例常常同时扫：一个文件被另一个实例先删了时，这边的 `os.Remove` 返回 ENOENT，若不算删掉就会接着删更新的条目，两次扫描加起来多删一倍、命中率下降。所以已经不在的文件算作删掉（`removeGone`）；列完目录后 stat 时已经不在的文件本来就跳过。列完目录后被另一个实例用过（mtime 更新）的条目仍按列出时的顺序删，影响小。`capture.go` 的 `prune` 有同样的情形（几个实例配置成同一个采样目录时），也用 `removeGone`。共享缓存自己的 `sweep` 只按时间删、没有大小目标，不受影响。
  - 收到 401 时（`account.reauth`）同时删掉共享文件，其他实例不会再读到被拒的凭据；读共享条目时 `exchanged` 只会从 false 变成 true，不会把本地已经切到换 token 的账号改回直接用。每个实例在 `maintain` 里删掉 2 小时没写过的文件。
  - systemd：所有实例 `User=comet`，`DynamicUser` 下同名的单元共用一个动态 uid；`RuntimeDirectory=comet`（`RuntimeDirectoryMode=0700`）、`RuntimeDirectoryPreserve=yes`，目录在实例来去时保留。systemd 用 idmapped 挂载，root 看到的属主是 65534，实例里看到的是自己的 uid（实测进入实例命名空间读写正常）。
  - 实测：swap 后新实例的第一个请求，有共享缓存 3 毫秒，没有时 0.99 秒（换 token 或查 `copilot_internal/user` 加拉模型目录）。

---

## 10. 安全

1. **token 不进日志**。账号在日志、错误信息里只以短 id 出现，`/stats` 里只有缓存的账号数。上游错误体写日志前截断到 300 字节。测试里有泄漏检查（见 9.3）。
2. **鉴权交给 GitHub**。comet 不保存、不比对任何 key：客户端的 GitHub token 只在内存里作为缓存的键（见 4.1），是否有效由 GitHub 换 token 或 Copilot 推理判定。一个客户端只能用到自己 token 对应的账号。
3. **服务端不持有账号**。公网监听不需要额外的 key：没有有效 GitHub token 的请求拿不到任何上游资源；不带 GitHub 前缀的值连缓存都不进。
4. **请求大小限制**。请求头 64KB；请求体单个上限与总量预算（见 6.2）；JSON 嵌套深度上限 256，超过回 400。
5. **上游主机校验**。`endpoints.api` 必须是 https 且主机在允许的后缀内（见 3.4）。
6. **请求头白名单**。客户端的 `Authorization`、`Cookie`、`X-Forwarded-*` 等不会到达上游。
7. **不写凭据文件**。comet 不读写任何 token 文件，客户端的 token 由客户端自己保管。
8. **管理端点不需要 token**。`/stats`、`/metrics`、`/healthz` 只有聚合计数和缓存账号数，不含凭据或单个账号的数据。
9. **仓库卫生**。示例里只有占位符；CI 里加一步 grep，发现 `gho_`、`ghu_`、`github_pat_` 后跟 20 个以上字符就失败。
10. **panic 隔离**。处理函数顶层 `recover`，回 500 并记录不含请求体的堆栈。

README 里写明：本项目使用的是 Copilot 的内部接口和官方客户端的身份标识，使用者需自行确认符合 GitHub 的服务条款。

---

## 11. Gemini 兼容层

> 这是 comet 唯一的翻译层（见 2.3）。
> 说 Gemini 协议的客户端（gemini-cli、google-genai SDK 等）连到 comet，comet 把请求翻译成 Copilot 的 `/chat/completions`，再把响应翻译回 Gemini 形状。
> 代码在 `gemini.go`（入口、错误、模型列表）、`gemini_req.go`（请求翻译）、`gemini_schema.go`（schema 清洗）、`gemini_resp.go`（响应翻译）、`gemini_limits.go`（上限）、`gemini_toolcache.go`（工具翻译的缓存）。

### 11.1 设计依据

| 事实 | 来源 |
|---|---|
| Copilot chat 在 assistant 消息上返回 `reasoning_opaque`，等价于 Gemini 的 `thoughtSignature`。流式时有工具调用就与 `tool_calls` 在同一个 delta 里，只有正文时在最后；非流式时在 `message` 上 | 线上运行事实 |
| Gemini 模型只要思考了就流 `reasoning_text`，没思考就没有：这时 `reasoning_opaque` 只有约 700 字符，`completion_tokens` 与正文相当。`low` 时 gemini-4-argon、gemini-4-carbon 多半不思考（13 次里分别 0 次、1 次有），gemini-4-argon 不指定强度时也是（5 次都没有）；同一请求重复发，结果可以不同。两种情况下首个 delta 都在 2 到 9 秒内到达 | 2026-12 直连实测（短提示词、无工具） |
| 下一轮把真实 opaque 原样放回 assistant 消息，Copilot 会使用它（`prompt_tokens` 上升），但仅限同一账号；外来或伪造的 opaque 被静默忽略（200） | 同上 |
| OpenAI 到 Gemini 方向丢掉 `reasoning_opaque` 是 Astra-Gate 出过的 bug。旧版本的 `ChatResponseDecoder.cs` 只把它当 `EncryptedContent`，`GeminiResponseEncoder` 只认 `Origin == Gemini` 的签名 | Astra-Gate `Protocol/Chat/ChatResponseDecoder.cs`、`Protocol/Gemini/GeminiResponseEncoder.cs` |
| Gemini 的 `parameters` 是 OpenAPI 子集（类型名大写、`nullable`、`propertyOrdering`）；大写类型名原样发给 Copilot 的 Gemini 模型会 400 `invalid request body` | Astra-Gate `GeminiSchemas.cs` |
| 一批 schema 写法会让 Copilot 的 Gemini 模型整请求 400，例如顶层联合、`anyOf` 与 `properties` 或 `type` 同级、元组 `items`、无 `items` 的数组、`required` 列了不存在的字段。分趟改写会互相改回被拒形状，必须跑到不动点 | 内部 Gemini 代理 `toolrules.go`、`toolschema.go`、`openai.go` 的 `sanitizeSchema` |
| 数字开头的函数名整请求 400 | 内部 Gemini 代理 `toolname.go` |
| 工具调用历史的坑：call 与 response 的 id 对不上、`functionResponse.name` 填成调用 id、孤立的 response、调用没有结果就接了别的消息、并行调用结果之间夹文本、末尾是 assistant、整段对话没有非空文字 | 内部 Gemini 代理 `contents.go`、`openai.go`（`fixOpenAIToolHistory`、`fixOpenAITextAndTail`） |
| Gemini 模型的 `reasoning_effort` 只认 `low`、`medium`、`high` | 内部 Gemini 代理 `reasoning.go`、`openai.go`（`mapGeminiEffort`） |
| 名字为空或缺参数的半截 `functionCall` 会被客户端当成一次调用执行，下一轮触发 400 `Tool name is required` | 内部 Gemini 代理 `callmerge.go` |
| Gemini 流的 `usageMetadata` 与 `finishReason` 只在最后一块；上游有「带用量却没有 finish」和中途断流两种异常结尾 | 内部 Gemini 代理 `finishtail.go`、`streamend.go` |
| Copilot 拒绝提示词的表现是空 `choices` 加 `usage`；Gemini 的对应表达是 `promptFeedback.blockReason` | Astra-Gate `GeminiResponseEncoder.PromptRefused` |
| 有的上游每块都发 `finish_reason:""`，它不是结束信号 | Astra-Gate `ChatResponseDecoder.cs` |
| Gemini 错误体 `{"error":{"code","message","status"}}`，`status` 是 google.rpc.Code 名 | Astra-Gate `GeminiCodec.StatusName` |

### 11.2 对外端点

| 客户端路径 | 处理 |
|---|---|
| `POST /v1beta/models/{model}:generateContent` | 翻译成 `/chat/completions`，`stream:false` |
| `POST /v1beta/models/{model}:streamGenerateContent?alt=sse` | 翻译，`stream:true`，输出 SSE |
| `POST /v1beta/models/{model}:streamGenerateContent`（无 `alt=sse`） | 翻译，`stream:true`，输出流式 JSON 数组（见 11.8） |
| `POST /v1beta/models/{model}:countTokens` | 本地估算，返回 `{"totalTokens":N}` |
| `GET /v1beta/models` | Gemini 形状的模型列表 |
| `GET /v1beta/models/{model}` | 单个模型，不存在回 404 `NOT_FOUND` |
| 以上全部的 `/v1/` 写法 | 同上 |

- **`GET /v1/models` 的冲突**：它已经是 OpenAI 列表。带 `x-goog-api-key` 头或 `?key=` 时返回 Gemini 形状，否则保持 OpenAI 形状。`/v1beta/models` 永远是 Gemini 形状。
- **`{model}`**：取 `r.URL.Path`，去掉可能重复的 `models/` 前缀，然后走现有的 `modelMap.resolve`。用户用 `COMET_MODEL_MAP` 把 `gemini-2.5-pro` 之类的名字指到 Copilot 的实际 id，不另设 Gemini 专用映射。
- **不支持的路径**：`embedContent`、`batchEmbedContents`、`cachedContents`、`files`、`tunedModels`、`:predict` 等一律 404 `NOT_FOUND`，消息写明不支持。
- **请求体里的 `model`**：忽略，以路径为准。

**凭据**（`admit` 与 `presentedKeys`，见 2.4、4.1）：Gemini 路径按顺序检查 `x-goog-api-key` 头、现有三种头、查询参数 `key`，取第一个带 GitHub token 前缀的值。没有则回 401 `UNAUTHENTICATED`。

- `key` 用手写的 RawQuery 扫描提取，只有含 `%` 或 `+` 时才调 `url.QueryUnescape`。
- 透传路径不看 `x-goog-api-key` 与 `?key=`，不多一次查找。
- RawQuery 永远不进日志，因为 token 在里面。

**路由的零开销**：`ServeHTTP` 的 `switch` 只在 `default:` 分支开头调 `s.routeGemini(w, r, path)`，返回 `false` 才落到 404。`/v1/models` 的 Gemini 判定在 `/models` 分支内。其它端点的匹配路径上没有 Gemini 的指令。

### 11.3 上游协议：只翻译到 `/chat/completions`

| 模型的 `supported_endpoints` | 处理 |
|---|---|
| 含 `/chat/completions`（Copilot 的 Gemini 模型，以及目录里同时列了 chat 的 Claude、GPT-4 类模型） | 翻译 |
| 只有 `/responses`（GPT-5 系） | 400 `INVALID_ARGUMENT`：`model "X" is only served via /v1/responses on Copilot; the Gemini-compatible endpoint requires /chat/completions support` |
| 只有 `/v1/messages` | 400，同上，指向 `/v1/messages` |
| 只有图片端点或 comet 不认得的端点 | 400，同上，指向图片端点或写 `endpoints comet does not serve`（见 2.2） |
| 目录未加载、模型未知或没列 `supported_endpoints` | 放行，交给上游 |

理由：

- 一个翻译目标只需要一套请求映射和一个流状态机。再加 Responses 与 Messages 两个目标，代码与测试是三倍，而且各有自己的 reasoning 回传格式（`encrypted_content`、`signature`）。
- Gemini 客户端的主要用途是用 Gemini 模型，它们在 Copilot 上走 chat，`reasoning_opaque` 也只在 chat 上有定义。
- 与 2.2 一致：给出明确的 400，比形状正确但语义有损的翻译好。

非 Gemini 模型经 chat 可用（实测 `claude-haiku-4.5` 经 Gemini 入口的工具调用正常，`mode:ANY`），但不保证思考连续性（见 11.6 末）。

### 11.4 接入现有流水线

原则：翻译只发生在发往上游这一段的两端，中间（`attempt`、同账号重试、401 重换）与透传路径共用，一行不复制。

**`headers.go`** 有两个 Gemini 的 `endpoint` 值：

```go
const ( ...; epGemini; epGeminiCount )   // String(): "gemini"、"gemini_count"
// epGemini.path() == "/chat/completions"；epGemini.bit() == bitChat
```

这样 `attempt` 的上游路径、目录位掩码检查、`stats.observe`、访问日志的 `ep=` 对 Gemini 入口不需要特殊处理。

**`body.go`**：`reqInfo` 有一个 `gem *gemReq`，透传路径上恒为 nil。

**`proxy.go`**：从发往上游起的后半段是 `dispatch`，`handleGenerate` 与 `handleGemini` 共用：

```go
// 接管 handler 对 bb 的那一个引用；le 由调用方 defer 写日志。
func (s *server) dispatch(w http.ResponseWriter, r *http.Request, ri *reqInfo, bb *bodyBuf, le *logEntry, start time.Time)
```

`handleGenerate` 做完前半段后调用 `dispatch`。`dispatch` 内只有两处分支，各是一次指针判空：

| 位置 | 分支 |
|---|---|
| 2xx | `if ri.gem != nil { s.serveGemini(...) } else { s.serveSuccess(...) }` |
| `writeFailure(w, f)` 的两处调用 | `if ri.gem != nil { s.writeGeminiFailure(w, f) } else { s.writeFailure(w, f) }` |

- comet 自己的错误（`writeError`、`writeModelNotFound`）靠 `ep == epGemini` 在 `writeError` 里多一个形状分支，调用点不变。
- `buildHeaders`：`ri.gem != nil` 时 `Accept` 按 `ri.stream` 取 `text/event-stream` 或 `application/json`，不沿用客户端的。其余头照旧。`x-goog-*` 不在白名单里，自然不转发。

**`stream.go`**：`relay` 的最后一个参数是接口，`idPinner` 与 `gemStream` 都实现它：

```go
type streamFilter interface {
    feed(chunk []byte) []byte   // 返回值在下一次调用前有效
    flush(err error) []byte     // 上游结束时调用；err 为 nil 表示正常 EOF
}
```

- `relay` 在读循环结束时把读错误（空闲超时用 `errIdle`）传给 `flush`。`idPinner.flush` 忽略参数。
- 透传时传真正的 nil 接口，判空成本与指针判空相同。
- `streamState` 有 `ping []byte`，为 nil 时用 `: ping\n\n`，保活定时器写它（见 11.9）。

**Gemini 的前半段**（`gemini.go` 的 `handleGemini`）：

1. 给译文申请额度：请求带 `Content-Length`（不超过 `COMET_MAX_BODY`）时，在读请求体之前用 `s.bud.acquire` 申请这么多，等待最多 5 秒，否则 503 `UNAVAILABLE`、`Retry-After: 5`。先申请再读，一个请求不会拿着一份额度去等另一份。
2. 读请求体，与透传路径同一份预算。
3. 模型解析与位掩码检查（11.3）。
4. `readGemini`：顶层扫描与上限（11.13），超限回 400。在此之前不对请求体做别的工作。
5. 上下文预检（12.2）。
6. 分块传输（没有 `Content-Length`）的请求体，这时再按 `len(in)` 申请译文的额度，规则同 1。
7. 媒体预处理（`prepareMedia`，12.4），然后 `gemBody.translate` 把请求体翻译进一个新的池化缓冲。只做一次，重试时重放翻译后的字节。译文超过 `2 × COMET_MAX_BODY` 回 413。
8. `bb.replace(out)` 立即归还原始缓冲，并放掉第 1 或第 6 步的额度。之后在途只占翻译后的一份。
9. 填 `reqInfo`：`ep=epGemini`、`model`、`upModel`、`stream`（开了联网搜索的请求发往上游时一律流式，12.3）、`initiator`、`vision`、`sess`（带 `X-Session-Id` 时用它，11.11）、`gem`。
10. 图片处理（`fitImages`，12.6）作用在译文上。
11. `s.dispatch(...)`。

`bufpool.go` 里的两个配套函数：

```go
// 释放当前持有的池化缓冲，换成 out，并把预算占用从旧值调整为 len(out)。
func (bb *bodyBuf) replace(out []byte)
func (b *budget) resize(old, new int64)   // 无条件调整，差额很小
```

### 11.5 请求翻译（`gemini_req.go`）

```go
type gemOpts struct {
    upModel    string
    stream     bool
    stripParts bool   // 复用 COMET_STRIP_PARTS
}
type gemReq struct {
    action          gemAction         // gemGenerate、gemStream、gemCount
    sse             bool              // alt=sse
    includeThoughts bool
    names           map[string]string // 改过名的函数：上游名 -> 客户端原名；没改名时为 nil
}
type gemResult struct {
    g         gemReq
    initiator string
    vision    bool
    sess      uint64
    maxOut    int64  // 写进译文的输出上限（max_tokens 或 max_completion_tokens），没有时为 0
}
type gemError struct{ status int; msg string }

func translateGemini(in, dst []byte, o gemOpts) (out []byte, res gemResult, err *gemError)
func readGemini(in []byte) (gemBody, *gemError)                                 // 顶层与上限，见 11.13
func (g *gemBody) translate(dst []byte, o gemOpts) ([]byte, gemResult, *gemError) // handleGemini 在 readGemini 之后调它
```

**做法**：延续 comet 的风格，不做整体 `json.Unmarshal`。

- 用 `scanGeminiTop`（`scanTop` 在跳过 `contents` 时顺便称重，11.13；小的请求体直接用 `scanTop`）一次拿到所有顶层键的片段。camelCase 与 snake_case 两种写法都认（`systemInstruction` 与 `system_instruction` 等），因为 Gemini 的 proto JSON 两种都收。
- 按固定顺序往 `dst` 追加输出：`model`、`messages`、`tools`、`tool_choice`、采样参数、`response_format`、`reasoning_effort`、`stream`、`stream_options`。输出字节是确定的，对上游提示词缓存友好。
- `contents` 按元素和 part 的边界遍历。大字段不解码：
  - `text` 的 JSON 字符串字面量原样拷贝，它本身就是合法的 JSON 字符串。
  - `inlineData.data` 的 base64 原样拷贝进 data URL。片段里含反斜杠时才走解码的慢路径。
  - `thoughtSignature` 原样拷贝。
- 只有小而结构化的部分才解码：`generationConfig`、`toolConfig`、`tools`（见 11.7）、`functionCall` 的 `name` 与 `id`。

**`contents` 的单次下降**。每个 content 元素只读一遍：进入 parts、`functionCall`、`functionResponse` 及其 `response` 对象、`inlineData`，按 part 记下各键的片段（`partRec`），读完一个元素再翻译。语义与按键逐层读取相同：「同名键取最后一个」「对象有语法错误时一个键都没有」「数组在坏元素之前的元素照常处理」。正确性的依据：`contents` 已被顶层 `skipValue` 接受，其内部的容器若能解析，其结尾与 `skipValue` 给出的相同；唯一的例外是含 `{`、`[` 或 `"` 的裸记号（如 `t{`、`1"`），`skipValue` 在单独读它时当作标量，在跳过外层容器时却会计入其中的括号或引号。遇到这种记号时该元素改用 `fields` / `forEachElem` / `eachMember` 逐层重读（`readContentSkipping`，只有坏输入才会这样）。`fields`（按键取多个片段）建在 `jsonscan.go` 的 `fieldsOf` 上，一个对象只扫一遍。part 多于 64 个的元素只记前 64 个，翻译时再读一遍，见 11.13。

- 工具结果的 `response`（不是单键字符串时）与调用的 `args` 不先转义进中间缓冲，而在序列化时直接转义写入（`cmsg.rawText`、`ccall.args`）。
- `extractDataURLImages`（12.7）在原始 JSON 不含小于 0x20 的字节时直接在原始字节上找（`hasCtl`），结果与在转义后的文本上找相同，否则先转义。`COMET_TOOL_RESULT_IMAGES=0`（`keepToolURLs`）时整个查找不运行。
- 调用 id 与函数名由构造保证只含 `[A-Za-z0-9_-]`，直接写成 JSON 字符串（`appendID`），不经过 `json.Marshal`。
- 会话键只读 `contents` 的第一个元素（11.11）。
- 输出上限由翻译器在写 `max_tokens` / `max_completion_tokens` 时记进 `gemResult.maxOut`，`handleGemini` 用它填访问日志的 `max_out`，不对译文再做一次顶层扫描（测试里的 `maxOutOf` 作参照，`TestGeminiMaxOutMatchesScan` 比对两者）。
- 翻译结果由 `testdata/gemini_golden/golden.txt` 的黄金输出（测试用到的全部请求体、手写变体与随机变异，四组选项，5768 条记录）和 `TestWalkersMatchSkippingPrimitives` 锁定，见 11.17。

`jsonscan.go` 里为本层用的原语：

```go
func eachMember(b []byte, obj span, fn func(key, val span) bool) bool // 遍历对象成员
func field2(b []byte, obj span, a, alt string) span                   // 两种键名取其一
func appendQuoted(dst, raw []byte) []byte                             // 把原始 JSON 字节转义成一个 JSON 字符串
func appendUnquoted(dst, lit []byte) ([]byte, bool)                   // JSON 字符串字面量解成字节
```

#### 11.5.1 顶层字段

| Gemini | chat | 说明 |
|---|---|---|
| 路径里的 `{model}` | `model` | 解析后的上游名 |
| `systemInstruction`（字符串、`{parts:[{text}]}` 或 `{text}`） | 第一条 `{"role":"system","content":"..."}` | 多个 text part 用 `\n\n` 连接；非文本 part 丢弃；其中的 `role` 忽略 |
| `contents` | `messages` | 见 11.5.2 |
| `tools`、`toolConfig` | `tools`、`tool_choice` | 见 11.5.4 |
| `generationConfig` | 见 11.5.3 | |
| `safetySettings`、`labels`、其它未知键 | 丢弃 | |
| `cachedContent` | 400 `INVALID_ARGUMENT` | 缓存里装的是上下文，静默丢弃会改变语义。消息写明 Copilot 的提示词缓存是隐式的 |
| 流式端点 | `"stream":true,"stream_options":{"include_usage":true}` | Copilot 的 Gemini 模型接受 `include_usage`，流末尾带 usage |

#### 11.5.2 `contents` 与 parts

角色：`model` 变 `assistant`；`user`、缺省、旧式的 `function` 或 `tool` 都按 user 侧处理。连续的 model content 合并成一条 assistant 消息。

| part | 所在角色 | chat |
|---|---|---|
| `text` | user | 只有一个文本 part 时 `content` 是字符串；否则是 `[{"type":"text","text":...}, ...]` |
| `text` | model | 各 part 的字符串内容直接拼接成 `content`。没有文本但有调用时 `content:null`（上游接受 `content:null` 加 `tool_calls`） |
| `text` 且 `thought:true` | model | 文本丢弃，同一 part 上的 `thoughtSignature` 保留 |
| `inlineData`，`image/svg+xml` | user | 上游只收位图：小 SVG 作为文本 part（`[image/svg+xml]` + 源码），开启 `COMET_SVG_RENDER` 时其余渲染成 PNG，否则按不支持处理，见 12.4 |
| `inlineData`，`image/*` | user | `{"type":"image_url","image_url":{"url":"data:<mime>;base64,<data>"}}`，置 `vision`（上游接受 `image/png` 的 data URL 并正确识别） |
| `inlineData`，`text/*`、`application/json` | user | base64 解码后作为文本 part；解码后超过 1MiB 按不支持处理 |
| `inlineData` 其它类型（pdf、音频、视频） | 任意 | 不支持 |
| `fileData`（任何 URI） | 任意 | 不支持。comet 不替客户端下载，Files API 与 `gs://` 也到不了 Copilot |
| `functionCall` | model | `tool_calls[]`，见 11.5.5 |
| `functionResponse` | user | `role:"tool"` 消息，见 11.5.5 |
| `executableCode`、`codeExecutionResult` | 任意 | 丢弃 |
| `thoughtSignature` | model | 见 11.6 |

「不支持」的统一处理由 `COMET_STRIP_PARTS` 决定，没有本层专用的配置：

- `COMET_STRIP_PARTS=1`（默认）：换成文本 part `[unsupported content omitted: <mime>]`。
- `COMET_STRIP_PARTS=0`：400 `INVALID_ARGUMENT`，消息里写出 content 与 part 的下标和 mime。

尾部修正，取自 内部 Gemini 代理 `openai.go` 的 `fixOpenAITextAndTail`：

- 整段对话（system 不算）没有任何非空文字时，给最后一条 user 消息追加 `{"type":"text","text":"."}`。否则上游回 `Request must contain at least one non-empty message`。
- 上游模型名以 `gemini` 开头，且最后一条是不带调用的 assistant 时，追加 `{"role":"user","content":"Continue."}`。其它模型不追加，Claude 把末尾 assistant 当作预填。这只管客户端自己发来的历史；流续写（12.10）在这之后才把 prefill 作为末尾 assistant 追加，实测 Copilot 的 Gemini 模型会从它接着写，那里有意不加 `Continue.`。
- 内容为空的消息整条跳过。

`initiator` 按 Gemini 原始输入判定，不看翻译结果：最后一个 content 是 user 且不含 `functionResponse` 时为 `user`，否则为 `agent`。追加的 `Continue.` 不改变这个判定。

#### 11.5.3 `generationConfig`

| Gemini | chat | 说明 |
|---|---|---|
| `temperature` | `temperature` | |
| `topP` | `top_p` | |
| `topK` | 丢弃 | chat 没有对应字段 |
| `maxOutputTokens` | `max_tokens` | 上游模型名以 `gpt-5`、`o1`、`o3`、`o4` 开头时用 `max_completion_tokens`（Astra-Gate `ChatCodec.cs`） |
| `stopSequences` | `stop` | 永远是列表，空则省略（0：字符串会 400） |
| `candidateCount` | 无 | 缺省或 1 接受；大于 1 回 400。流状态机因此只需处理一个候选 |
| `responseMimeType: application/json`，无 schema | `response_format:{"type":"json_object"}` | |
| 同上，带 `responseJsonSchema` 或 `responseSchema` | `response_format:{"type":"json_schema","json_schema":{"name":"response","schema":{...}}}` | `responseJsonSchema` 优先；`responseSchema` 先过 11.7 的 A 层转换 |
| `responseMimeType: text/plain` | 无 | |
| 其它 `responseMimeType` | 400 | |
| `thinkingConfig.thinkingLevel` | `reasoning_effort` | 转小写，去掉 `THINKING_LEVEL_` 前缀，再按模型夹取 |
| `thinkingConfig.thinkingBudget` | `reasoning_effort` | 仅在没有 `thinkingLevel` 时生效：`-1` 省略；`0` 到 `2048` 为 `low`；到 `8192` 为 `medium`；更大为 `high` |
| `thinkingConfig.includeThoughts` | 不发上游 | 只记入 `gemReq.includeThoughts`，决定响应里是否输出 thought part |
| `responseModalities` 含 `IMAGE` 或 `AUDIO` | 400 | |
| `seed`、`presencePenalty`、`frequencyPenalty`、`responseLogprobs`、`logprobs`、`speechConfig`、`mediaResolution` 等 | 丢弃 | Copilot 的 Gemini 模型是否接受它们没有证据；多发一个未知字段的代价是整请求 400 |

**JSON 输出在 Gemini 模型上**：实测 Copilot 的 Gemini 模型静默忽略 `response_format`，`json_schema` 与 `json_object` 都不生效（gpt-4.1 上生效）。所以上游模型名以 `gemini` 开头时，`responseMimeType: application/json` 还把要求写进 system：`Respond with only a single JSON value and nothing else: no prose, no markdown code fences.`，有 schema 时再加 `It must conform to this JSON Schema: <schema>`（schema 是写进 `response_format` 的同一份字节）。已有 system 消息时用 `\n\n` 接在它后面，否则新建第一条 system 消息。`response_format` 仍照发。实测这样连续 3 次得到合法 JSON。

`reasoning_effort` 的夹取（内部 Gemini 代理 `mapGeminiEffort`）：

- 上游模型名以 `gemini` 开头：只允许 `low`、`medium`、`high`。`none` 和 `minimal` 变 `low`，`xhigh` 和 `max` 变 `high`，其它值不发。
- 其它模型：原值透传（`thinkingLevel` 为 `THINKING_LEVEL_UNSPECIFIED` 时不发）。
- 请求里没有 `thinkingConfig` 时不发 `reasoning_effort`。

#### 11.5.4 `tools` 与 `toolConfig`

- **`functionDeclarations[]`**（及 `function_declarations`）逐个变成 `{"type":"function","function":{"name","description","parameters"}}`。
  - `parametersJsonSchema` 优先于 `parameters`。
  - 两者都没有时用 `{"type":"object","properties":{}}`。
  - 声明里的 `response`（输出 schema）丢弃。
  - schema 清洗见 11.7；一个 `tools` 翻译成的声明按字节缓存，见 11.14。
- **内置工具**（`googleSearch`、`googleSearchRetrieval`、`codeExecution`、`urlContext`、`computerUse`、`fileSearch`、`googleMaps`）：
  - 开了联网搜索（`COMET_WEB_SEARCH`）时，`googleSearch` 与 `googleSearchRetrieval` 由 comet 模拟：注入函数 `web_search`（与客户端的函数重名时叫 `comet_web_search`），见 12.3。下面两条说的是其余情形。
  - 请求里只有内置工具、没有任何函数声明：400 `INVALID_ARGUMENT`，`tool "googleSearch" is not available via Copilot`。这种请求的全部目的就是那个内置工具，丢掉后模型会凭空作答。报错里写哪个工具是确定的：第一个含内置工具的 tool 对象里，按名字字母序最前的那个（两种拼写归一成同一个键）。
  - 与函数声明并存：丢弃内置工具，agent 请求照常工作。
- **函数名清洗**（`sanitizeToolName`）。内部 Gemini 代理 `toolname.go` 的教训，推广到 OpenAI 的名字规则 `[A-Za-z0-9_-]{1,64}`：
  - 规则之外的字符换成 `_`；数字开头的前面加 `_`；超过 64 字节截断；清洗后重名的追加 `_2`、`_3`。
  - 声明、`allowedFunctionNames`、历史里的 `functionCall.name` 用同一个函数。
  - 发生改名时把「上游名到原名」记进 `gemReq.names`，响应侧据此精确还原。内部代理 的响应侧没有请求状态，只能按形状猜；comet 有每请求状态，不会误伤。
- **`toolConfig.functionCallingConfig`**：

| `mode` | `allowedFunctionNames` | `tool_choice` |
|---|---|---|
| 缺省、`AUTO`、`MODE_UNSPECIFIED`、`VALIDATED` | 任意 | `"auto"` |
| `NONE` | 任意 | `"none"` |
| `ANY` | 空 | `"required"` |
| `ANY` | 恰好一个 | `{"type":"function","function":{"name":X}}` |
| `ANY` | 多个 | `"required"`，并把发往上游的 `tools` 过滤成这几个 |

翻译后没有任何 `tools` 时不发 `tool_choice`（0：会 400）。

#### 11.5.5 工具调用的 id 与配对

Gemini 的 `functionCall.id` 是可选的，很多客户端不带，而 chat 要求每个调用有 id、每个结果指明 id。翻译器在遍历 `contents` 时维护一个待配对队列 `pending`（`pendQueue`：配上的调用只打标记；超过 16 个待配对调用时按 id、按名字、按「名字且客户端没给 id」各建一张按顺序穿起来的表，下面每条规则取第一个都不用扫队列，见 11.13）。

**调用的 id**：

- 客户端带了 `id`，且是 1 到 64 字节的 `[A-Za-z0-9_-]`：原样使用。comet 的响应总是带上游的 `tool_call.id`（11.8），回显 id 的客户端因此让上游看到它自己的 id，缓存前缀逐字节一致。
- 带了但不合规：`call_` 加 `fnv64(id)` 的十六进制。
- 没带：`call_<上游函数名>_<该名字在整段对话中的序号>`。它由位置决定，同一段历史每一轮都翻译出相同的字节。做法取自 Astra-Gate `GeminiRequests.DecodeState`。

**`functionCall` 到 `tool_calls[]`**：

- `function.arguments` 是 `args` 原始字节经 `appendQuoted` 转义成的字符串。
- `args` 缺失、为 null 或不是对象时是 `"{}"`。

**`functionResponse` 的配对**，按顺序取第一条成立的（内部 Gemini 代理 `contents.go` 第 1 项与 Astra-Gate `DecodeFunctionResponse` 的合并）：

1. response 带 `id`，且等于某个待配对调用的 id：配它。
2. response 带 `id`，没有 id 相等的，但有同名且客户端没给 id 的待配对调用：配最早的那个，tool 消息用该调用的合成 id。
3. 没带 `id`：配最早的同名待配对调用。
4. 名字对不上任何待配对调用（常见于 `name` 填成了调用 id，或为空）：配队首（FIFO）。
5. 队列为空（孤立的结果）：不产生 tool 消息，把内容并入随后的 user 消息，文本为 `[tool result <name>] <内容>`。

**tool 消息的 `content`**：

- `response` 是单键对象，键是 `output`、`result` 或 `content`，且值是字符串：取该字符串字面量，原样拷贝。
- 否则：整个 `response` 对象的原始 JSON，经 `appendQuoted`。
- `functionResponse.parts[]` 里的 `inlineData` 图片：chat 的 tool 消息只能是文本，所以挪到紧随其后的 user 消息里，前面加一个文本 part `[image from tool <name>]`。
- `functionResponse.parts[]` 里的其他文件（Word 文档、`text/*`、JSON，转成文字；开了 strip 时不支持类型的占位说明）同样挪到紧随其后的 user 消息里，前面加 `[file from tool <name>]`，排在图片前面。

**顺序与补全**：

- 一个 user content 里的所有 tool 消息先发出，按对应调用在 assistant 消息里的顺序排列；该 content 剩下的文本和图片 part 随后合成一条 user 消息。并行调用的结果之间夹一条 user 文本会被拒（内部代理 `dropDuplicateToolText` 的注释）。
- 轮到下一条非 tool 消息或对话结束时，队列里还有没结果的调用：为每个补一条 `{"role":"tool","tool_call_id":id,"content":"(no result: this tool call was not completed)"}`（内部代理 `addMissingResponses`、`fixOpenAIToolHistory`）。
- 历史里名字为空的 `functionCall`：紧跟在一个无参数调用之后时并入前者（取它的 `args`）。否则丢弃该调用，它的结果按孤立结果处理。

### 11.6 `thoughtSignature` 与 `reasoning_opaque`

这是本层最容易丢、丢了又不报错的字段，两个方向都必须有专门的测试。

**响应方向**（`reasoning_opaque` 到 `thoughtSignature`）：

- Copilot 的 Gemini 模型在有调用的轮次和纯文本轮次都返回 opaque：非流式在 `message` 上，流式在结束前的 delta 里（有调用时与第一个调用同一个 delta）。
- 记住本轮收到的 opaque，流式时取最近一个非空值。
- 挂在本轮第一个 `functionCall` part 上，作为与 `functionCall` 同级的 `"thoughtSignature"`。并行调用只有第一个带，与原生 Gemini 一致。
- 本轮没有任何调用时：非流式挂在文本 part 上；流式挂在结束块的空文本 part 上（`{"text":"","thoughtSignature":"..."}`）。原生 Gemini 也这样发，Astra-Gate 的 `SignaturePart` 同此。
- opaque 的字符串字面量原样拷贝，不解码。

**请求方向**（`thoughtSignature` 到 `reasoning_opaque`）：

- 每条合并后的 assistant 消息取其中第一个非空的 `thoughtSignature`，优先取 `functionCall` part 上的，写成消息顶层的 `"reasoning_opaque":"..."`。
- 只带签名的空文本 part 不贡献 `content`。
- 不校验、不过滤签名内容。外来签名（客户端自造的占位值、别的账号的 opaque）上游会静默忽略。
- 上游采用回传的签名：实测同一会话的第二轮带签名时 `promptTokenCount` 是 157，不带时 100（两轮在同一账号，第二轮 `X-Initiator: agent`）。

**`reasoning_text`**：

- delta 或 message 上的 `reasoning_text` 非空，且请求开了 `includeThoughts`：输出 `{"text":"...","thought":true}`。否则丢弃。
- Copilot 的 Gemini 模型思考时会发它（见 11.1）。请求没开 `includeThoughts` 时，客户端在整个思考期间收不到内容，首字要等到正文或第一个完整的工具调用。
- 历史里的 thought 文本不回传上游。

**已知限制**（写进 README）：

- 签名只在同一 Copilot 账号上有效。每个客户端只用自己 token 的账号，所以多轮自然落在同一账号。客户端换了 token 后，旧签名被忽略，表现为一次缓存未命中，不会报错。
- Claude 模型的扩展思考需要思考文本与签名成对回传，本层不回传思考文本，所以不保证连续性。需要它的用户走原生的 `/v1/messages`。

### 11.7 工具 schema 清洗（`gemini_schema.go`）

**保序树**。`encoding/json` 解到 `map` 会按字母序重排属性。Gemini 按 schema 里的属性顺序生成结构化输出，重排会改变「先推理、后结论」这类依赖顺序的 schema 的行为，所以用一个最小的保序树：

```go
type onode struct {
    kind byte      // 'o' 对象、'a' 数组、's' 标量
    raw  []byte    // 标量的原始字节，直接指向请求体，不解码
    keys []string  // 对象的键，保持出现顺序
    vals []*onode  // 对象的值或数组的元素
}
func parseONode(b []byte, sp span, depth int) (*onode, bool) // 深度上限 64
func appendONode(dst []byte, n *onode, w *schemaWork) []byte                  // w 为 nil 时不计工作量
func cleanSchema(root *onode, openAPI, geminiRules bool) (unresolved bool)
func cleanSchemaIn(root *onode, geminiRules bool, w *schemaWork) (unresolved bool) // 计工作量，见 11.13
```

- 建在 `eachMember` 与 `nextElem` 之上，约一百多行，不引入第三方模块。
- 深度上限取 64，因为下游解析请求时超过 64 层整请求 400（内部代理 `nested_union` 的注释）。
- 只解析 `tools` 与 `responseSchema` 这两段，其余请求体不建树。

**遍历规则**（内部代理 `toolschema.go` 的教训）：

- 只进入值是 schema 的位置：
  - 「名字到 schema」的表：`properties`、`$defs`、`definitions`、`patternProperties`。表的键是属性名，不是关键字。
  - 单个 schema：`items`、`additionalProperties`、`not`、`if`、`then`、`else`、`contains`。
  - schema 列表：`anyOf`、`oneOf`、`allOf`。
- `enum`、`default`、`example`、`const`、`required`、`description` 是数据，不进去。
- 所有规则在整棵树上反复跑，直到一轮没有改动，最多 8 轮。不分趟，因为分趟的后一趟会把前一趟修好的形状改回去。
- 一个请求的清洗共用一份预算（`schemaWork`，11.13）：访问一个节点按规则在那里读的宽度和字节算单位，写出一个节点、`propertyOrdering` 放一个名字或属性各算一个单位，写出的字节另有上限；用完任何一项时遍历和输出都停下，回 400。`items_beside_any_of` 把同一个 `items` 放进每个分支，树会变成共享子树的图，没有这个预算时遍历和输出按路径展开，每层翻倍。
- 到上限仍有命中时请求照发，记一条日志。

**A 层：格式转换，对所有模型生效。**

| 规则 | 来源 |
|---|---|
| `parameters` 与 `responseSchema`（OpenAPI 子集）的类型名转小写；`TYPE_UNSPECIFIED` 删除 | Astra-Gate `GeminiSchemas.cs` |
| `nullable:true` 改成 `type:[t,"null"]`；没有 `type` 而有 `anyOf` 时追加 `{"type":"null"}`；`enum` 里补 `null` | 同上 |
| `propertyOrdering`：先按它重排 `properties`，再删除该键 | 同上（Astra-Gate 直接丢弃；这里多做一步重排以保留语义） |
| `any_of`、`additional_properties`、`prefix_items` 改成 JSON Schema 的写法 | 内部代理 `toolschema.go` 的键表 |
| 删除 `$schema`、`propertyNames` | 内部代理 `openai.go` 的 `sanitizeSchema` |
| `type` 写成列表时类型名必须小写 | 内部代理 `type_list_upper` |
| 顶层是 object 却没有 `properties`：补 `"properties":{}` | 内部代理 `root_object_no_properties` |

**B 层：Copilot 的 Gemini 模型会拒的写法，仅当上游模型名以 `gemini` 开头时生效。** 每条都只放宽约束，不改含义。规则名与 内部代理 `toolrules.go` 一致，便于对照。

| 规则 | 改写 |
|---|---|
| `decl_empty_name` | 删掉名字为空的函数声明 |
| `decl_duplicate_name` | 同名声明只留第一个 |
| `properties_not_object`、`required_not_list` | 删掉该键 |
| `property_not_schema` | 属性值不是对象时改成 `{"type":"string"}`，原值是字符串则留作 `description` |
| `properties_no_type` | 写了 `properties` 却没写 `type`：补 `object`（按作者本意，严格说比「非对象不限」收紧了一点）；同时写了 `items` 的拆成 `anyOf:[object, array, {}]`。同级有 `anyOf` 的由下面的合并规则处理 |
| `nested_union` | `anyOf` 的分支本身只有 `anyOf` 时拍平 |
| `root_union` | 顶层出现 `anyOf` 或 `oneOf`（不论同级有没有 `type`）：合成一个 object，收齐各分支的 `properties`，不留 `required` |
| `tuple_items` | `prefixItems` 或列表形式的 `items`：取各位置共同的 schema，不止一种时写成 `anyOf` |
| `items_no_type` | 写了 `items` 却没写 `type`：改写成等价的 `anyOf:[{type:array, items, 数组约束}, {其余约束}]` |
| `type_union_split` | `type` 列表里有两种以上非 null 类型且含 `array` / `object`，或非 object 类型带 `properties`：拆成 `anyOf`，每个类型一个分支，约束与 `enum` / `const` / `default` 按类型分进分支（不含时补 object 分支收下 `properties`）。只列标量类型的列表不动。排在 `enum_on_array` 之前 |
| `enum_on_array` | 数组上的 `enum` 挪到 `items`，挪不了就删 |
| `enum_empty_string` | 去掉 `enum` 里的 `""`，去完为空则删 `enum` |
| `items_on_non_array` | 删 `items` |
| `items_beside_any_of` | 不写 `type` 也不写 `properties`、同级有 `anyOf` 的 `items`：把它和其余数组约束放进每个是数组或不写 `type` 的分支（分支里已有的不覆盖），再从这里删掉。排在下面两条之前 |
| `any_of_beside_properties` | 把各分支的 `properties` 并入，删 `anyOf`。排在下一条之前 |
| `any_of_beside_type` | 删同级的 `type` |
| `array_no_items` | 补 `"items":{}`；`type` 是列表时补 `{"type":"string"}` |
| `enum_no_type` | `anyOf` 或 `oneOf` 之下不写 `type` 的 `enum`：按枚举值补 `type`，类型混杂则删 `enum` |
| `required_unknown` | 删掉 `required` 里 `properties` 没有的项 |

`properties_no_type`、`items_no_type`、`type_union_split` 来自 内部代理 的抓包回放（链路 Gemini → new-api → Copilot，错误同为 400 `invalid request body`），改写后的形状都在那条链路上回放为 200。comet 直连 Copilot 时，顶层 `anyOf` 与 `type` 同级、元组 `items`、`enum` 含空串、`required` 含不存在字段、数字开头函数名的组合请求经 B 层清洗后回 200 并正确调用；没有逐条验证每条规则在直连时是否仍必要。

本层不做的：

- 函数声明 512 个上限、`description` 一百万字节上限。它们是 内部代理 所在链路上测得的，直连 Copilot 时是否存在未经验证；comet 不预先拒绝，由上游报错。
- 图片缩放、GIF 转 PNG、下载远程图片。它们需要图像编解码与出站请求，不在本层（图片与媒体的可选功能见 12.4、12.6）。

### 11.8 响应翻译（`gemini_resp.go`）

```go
type gemUsage struct{ prompt, completion, total, cached, reasoning int64; ok bool }

// 非流式：把一个完整的 chat completion 转成 GenerateContentResponse。
func gemConvertJSON(dst, body []byte, g *gemReq, fbModel, fbID string) ([]byte, gemUsage, bool)

// 流式：实现 streamFilter。
type gemStream struct {
    g       *gemReq
    array   bool          // 无 alt=sse 的 JSON 数组形式
    state   uint8         // gsStart、gsOpen、gsFinished、gsDone
    line    []byte        // 跨读取的半行
    out     []byte        // 复用的输出缓冲
    id, model []byte
    sig     []byte        // 待挂的 reasoning_opaque 字面量
    sigUsed bool
    calls   []gemCallAcc  // 通常一到几个，线性查找
    finish  string        // 已映射的 finishReason
    emitted bool          // 是否发出过任何 part
    usage   gemUsage
}
type gemCallAcc struct {
    key      uint32   // choice.index<<16 | tool_call.index
    id, name string
    args     []byte
}
func newGemStream(g *gemReq, array bool, fbModel, fbID string) *gemStream
func (t *gemStream) feed(chunk []byte) []byte
func (t *gemStream) flush(err error) []byte
```

`serveGemini` 按上游响应的 `Content-Type` 选路径，不按请求：

| 上游 | 客户端要流式 | 做法 |
|---|---|---|
| `text/event-stream` | 是 | `relay(st, body, true, cancel, newGemStream(...))` |
| JSON | 否 | 读完（上限 `COMET_MAX_BODY`），`gemConvertJSON`，带 `Content-Length` 写出 |
| JSON | 是 | `gemConvertJSON` 的结果作为唯一一个事件按流式成帧写出 |

响应头：`Content-Type` 由 comet 设置（SSE 为 `text/event-stream`，其余 `application/json`）。`x-request-id` 等白名单头照常转发。流式补 `Cache-Control: no-cache` 与 `X-Accel-Buffering: no`。

#### 11.8.1 字段映射（两条路径共用）

| chat | Gemini |
|---|---|
| `id` | `responseId`；缺失用请求 id |
| `model` | `modelVersion`；缺失用上游模型名 |
| （无） | `cometVersion`：comet 的版本号，每个响应对象都带。前置网关会丢掉响应头，但原样转发响应体，下游靠它认出是哪个 comet 版本回的；Gemini 客户端忽略不认识的字段。`modelVersion` 不动，网关按它识别模型 |
| `choices[*]` | 全部合并进 `candidates[0]`，`index:0`，`content.role:"model"` |
| `message.content` 或 `delta.content` | `{"text":...}` |
| `reasoning_text` | `{"text":...,"thought":true}`，仅当 `includeThoughts` |
| `reasoning_opaque` | `thoughtSignature`，见 11.6 |
| `tool_calls[]` | `{"functionCall":{"name","args","id"}}` |
| `finish_reason` | `finishReason` |
| `usage` | `usageMetadata` |
| 空 `choices` 加 `usage`，且没有产出任何内容 | `{"candidates":[],"promptFeedback":{"blockReason":"OTHER"},"usageMetadata":{...}}` |

`choices` 合并：`candidateCount` 被限制为 1，所以多个 choice 只可能是上游把一次回答拆开（假定 Copilot 的 Claude 模型经 chat 时把文本和 `tool_calls` 放在不同的 choice 里，未经验证）。parts 按 choice 顺序拼接。

`functionCall` 的细节：

- `name`：经 `gemReq.names` 还原成客户端的原名。
- `args`：`arguments` 字符串解开后必须是一个完整的 JSON 对象，原样嵌入。为空或不是对象时用 `{}`。
- `id`：上游的 `tool_call.id`。缺失时生成 `call_` 加 24 位随机十六进制。
- 名字为空的调用不输出，记一条日志（11.1 的 callmerge 一行）。

`finish_reason`：

| chat | Gemini |
|---|---|
| `stop`、`tool_calls`、`function_call` | `STOP` |
| `length` | `MAX_TOKENS` |
| `content_filter` | `SAFETY` |
| 其它非空值 | `OTHER` |
| `""` 或 null | 不是结束信号 |

多个 choice 的结束原因不同时，`MAX_TOKENS` 与 `SAFETY` 优先于 `STOP`。

`usage`：

| Gemini | 取值 |
|---|---|
| `promptTokenCount` | `prompt_tokens` |
| `cachedContentTokenCount` | `prompt_tokens_details.cached_tokens`，为 0 时省略 |
| `thoughtsTokenCount` | `completion_tokens_details.reasoning_tokens`，为 0 时省略 |
| `candidatesTokenCount` | `completion_tokens - reasoning_tokens`；`reasoning_tokens` 大于 `completion_tokens` 时取 `completion_tokens` |
| `totalTokenCount` | `total_tokens`；缺失时 `prompt_tokens + completion_tokens` |

`completion_tokens` 已包含思考用的 token（实测思考过的回答，它远大于正文的 token 数）。Copilot 的 Gemini 模型的 usage 不带 `reasoning_tokens` 明细，这时 `candidatesTokenCount` 就是 `completion_tokens`，含思考。

#### 11.8.2 流式状态机

**成帧**：

- 上游按行切，认 `\n` 与 `\r\n`。只处理 `data:` 行，注释、`event:`、空行忽略。
- 半行存进 `line`，上限 4MiB，超过按上游错误结束。
- 每个事件用 `scanTop` 和 `field` 取片段，不做 `json.Unmarshal`。纯文本 delta 的路径是「取 `choices[0].delta.content` 的字符串字面量，原样拷进输出模板」，零分配。
- 一次上游读取里的多个事件翻译后拼成一次写出和一次 flush。

**输出成帧**：

| 形式 | 每个事件 | 结束 |
|---|---|---|
| SSE（`alt=sse`） | `data: {...}\n\n` | 无 `[DONE]`，Gemini 的 SSE 没有它 |
| JSON 数组 | 第一个前面加 `[`，之后每个前面加 `,`；每个后面跟 `\n\n` | `]`；一个事件都没有时输出 `[]` |

数组元素后的 `\n\n` 是合法的 JSON 空白。它让 `streamState.boundary` 的两字节判断不用改。

**状态与转移**：

| 状态 | 输入 | 动作 | 下一状态 |
|---|---|---|---|
| `gsStart` | 任意数据块 | 记 `id`、`model`，然后按 `gsOpen` 的规则处理这一块 | `gsOpen` |
| `gsOpen` | `delta.content` 非空 | 立即输出一个文本块，`emitted = true` | `gsOpen` |
| `gsOpen` | `delta.reasoning_text` 非空 | `includeThoughts` 时输出 thought 块，否则丢弃 | `gsOpen` |
| `gsOpen` | `delta.reasoning_opaque` 非空 | 存入 `sig` | `gsOpen` |
| `gsOpen` | `delta.tool_calls[i]` | 按 `key` 找累加器：没有就新建并记 `id`、`name`；`function.arguments` 片段经 `appendUnquoted` 追加到 `args`，同时增量扫描括号深度（跳过字符串和转义）。处理完这个 delta 后，从头数起已经完整的调用立即发出（见下文「及时发出」） | `gsOpen` |
| `gsOpen` | `finish_reason` 非空 | 冲刷全部累加器，记 `finish` | `gsFinished` |
| `gsOpen`、`gsFinished` | 带 `usage` 的块 | 记 `usage` | 不变 |
| `gsOpen`、`gsFinished` | 带 `error` 的块 | 输出错误事件（11.10） | `gsDone` |
| `gsFinished` | `data: [DONE]`，或 `flush(nil)` | 输出结束块 | `gsDone` |
| `gsOpen` | `data: [DONE]`，或已收到 `usage` 后 `flush(nil)` | 冲刷累加器，`finish` 取 `STOP`，输出结束块。空 `choices` 且 `emitted == false` 时改为输出 `promptFeedback` 块 | `gsDone` |
| `gsOpen` | `flush(nil)`，既没有 finish 也没有 `usage` | 丢弃未完成的累加器，输出错误事件（502，`UNAVAILABLE`，`upstream stream ended unexpectedly`） | `gsDone` |
| 任意未结束状态 | `flush(err)`，`err != nil` | 输出错误事件；`errIdle` 用 504 `DEADLINE_EXCEEDED`，其它用 502 `UNAVAILABLE` | `gsDone` |
| `gsDone` | 任意 | 忽略 | `gsDone` |

**及时发出**：

- Copilot 的并行调用是一个写完再写下一个，实测 gemini-4-carbon 三个调用间隔约 14 秒，每个调用的 `arguments` 在一个 delta 里给全，`reasoning_opaque` 和第一个调用在同一个 delta 里。等到 `finish_reason` 才把全部调用一起发出的话，客户端要等最后一个调用，中间整段流没有内容；所以每个调用一完整就发出。
- 调用完整的条件：已有名字，`args` 的顶层对象已经闭合，并且是合法的 JSON 对象。闭合后不能再有非空白字符，所以后面的 delta 不可能再延长它。
- 处理完一个 delta 后，按上游顺序从头数，已经发出或已经完整的调用连成的前缀里，没发出的放进一个块里发出。某个调用还没写完时，排在它后面的调用即使完整也先等着，保证顺序。同一个 delta 里写完的几个调用仍然在同一个块里。
- 收集模式（非流式客户端）和开了联网搜索的请求不提前发：搜索轮次要看到全部调用才能决定。
- 签名：Copilot 的 `reasoning_opaque` 和第一个调用在同一个 delta 里，所以挂在第一个调用上。若上游在第一个调用发出之后才给签名，它落在结束块的空文本 part 上（与没有调用时相同），请求侧照样能取回。
- 代价：调用发出后流再出错（截断、上游错误、空闲超时、4MiB 上限），客户端会先收到调用、再收到错误事件。已发出的调用后面又来了非空白内容时丢弃并记日志。
- 发出后放掉它的 `args`，并从 4MiB 合计里扣掉。客户端（google-genai、gemini-cli，以及按 `id` 区分调用的网关）把同一轮的多个块拼成一个 content，原生 Gemini 也会分块发。

**冲刷累加器**（`finish_reason`、`[DONE]` 或流结束时）：

- 还没发出的调用放进同一个块的 `parts` 里。并行调用在原生 Gemini 里就在同一个 content 里。
- 第一个调用带 `thoughtSignature`（若 `sig` 未用过），置 `sigUsed`。
- 调用只以完整形态输出：`args` 必须是完整的 JSON 对象。comet 不会发出半截调用，所以 内部代理 `callmerge.go` 要修的那种拆分在这里不会产生。
- 所有累加器的 `args` 合计上限 4MiB，超过按上游错误结束。

**结束块**的形状固定，`finishReason` 与 `usageMetadata` 永远在同一块里且只出现一次：

```json
{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP","index":0}],
 "usageMetadata":{...},"modelVersion":"...","responseId":"...","cometVersion":"v0.7.7"}
```

`sig` 还没用过时，那个空文本 part 带上 `thoughtSignature`。上游没给 `usage` 时省略 `usageMetadata`。

**与 内部代理 `streamend.go` 的差别**：内部代理 在断流时补一个带估算用量的结束块，因为它的下游按用量计费。comet 不计费，断流时如实输出错误事件，不伪造 `STOP`，也不估算用量。

### 11.9 保活

- 时机与 5.6 相同：只在上游响应头到达之后，客户端已有 `COMET_KEEPALIVE` 没收到字节且停在事件边界时发，按 comet 的写出计时，不按上游的读取。
- 上游有不少块翻译后什么都不写：`includeThoughts` 为假时的 `reasoning_text`；`reasoning_opaque`（存进 `sig`）；工具调用的 delta，在调用的参数闭合之前（排在它后面的完整调用也要等它），开了联网搜索时要等到这一轮结束；只有 `role`、空 `content` 或空 `delta` 的块；只带 `usage` 的块；`finish_reason` 块在没有待发调用时（结束块等 `[DONE]` 或 EOF 才写）；注释、`event:` 行、不是 JSON 对象的 `data:`；结束（`gsDone`）之后的一切。这些块持续到来时保活照发。
- 翻译器只写完整的事件，所以保活不会落进半个事件：不显示的推理、参数还在累加的工具调用，在客户端看来只是两个完整的块之间暂时没有输出，保活块落在它们之间。上游安静时（例如并行调用之间）发的也是同一个空文本块。
- 结束块或错误事件写出后不再发（5.6）。数组形式在 `]` 之后不停在事件边界，本来就不会发。
- 联网搜索的轮次之间（搜索、等预算、发下一轮请求）由 `withPings` 每 `min(COMET_KEEPALIVE, 5s)` 发一次，第一次在客户端上次收到字节之后满一个周期时发；每一轮的流仍走 `relay`。
- Gemini 流的保活内容不同，通过 `streamState.ping` 注入：

| 形式 | 保活字节 | 原因 |
|---|---|---|
| SSE | `data: {"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"index":0}]}\n\n` | 部分 Gemini SDK 的 SSE 解析只剥掉 `data: ` 前缀就做 JSON 解析，遇到注释行可能报错（未经验证：gemini-cli 与 google-genai SDK 都没有实测过，兼容性只用 curl 按协议验证）。空文本块是原生 Gemini 也会发的合法块，对拼接出的文本没有影响 |
| JSON 数组 | `\n` | 元素之间的空白是合法 JSON |

- 对照：内部 Gemini 代理 `keepalive.go` 默认发 `: ping`，它的下游是另一个网关而不是 SDK，所以不能作为 SDK 兼容的证据。
- 非流式的 `generateContent` 无法保活，与 5.6 一致。
- 空闲超时用 `COMET_STREAM_IDLE_TIMEOUT`，按上游读取计，触发时走 11.8.2 的 `flush(errIdle)`。

### 11.10 错误映射

Gemini 的 SDK 靠 `error.status` 与 HTTP 状态码决定是否重试，所以这个入口的错误全部改写成 Gemini 形状（其它入口的上游错误原样转发，2.5）：

```json
{"error":{"code":429,"message":"...","status":"RESOURCE_EXHAUSTED"}}
```

```go
func geminiStatus(httpStatus int) (outHTTP int, status string)
func appendGeminiError(dst []byte, httpStatus int, msg string) []byte
func (s *server) writeGeminiFailure(w http.ResponseWriter, f *failure)
```

| 输入状态码 | 输出状态码 | `status` |
|---|---|---|
| 400、413 | 不变 | `INVALID_ARGUMENT` |
| 422 | 400 | `INVALID_ARGUMENT` |
| 401 | 401 | `UNAUTHENTICATED` |
| 402 | 429 | `RESOURCE_EXHAUSTED` |
| 403 | 403 | `PERMISSION_DENIED` |
| 404 | 404 | `NOT_FOUND` |
| 405、501 | 不变 | `UNIMPLEMENTED` |
| 408、504 | 不变 | `DEADLINE_EXCEEDED` |
| 429 | 429 | `RESOURCE_EXHAUSTED` |
| 499 | 499 | `CANCELLED` |
| 502、503 | 不变 | `UNAVAILABLE` |
| 其它 5xx | 不变 | `INTERNAL` |
| 其它 4xx | 不变 | `INVALID_ARGUMENT` |

`code` 字段等于输出的 HTTP 状态码。402 改成 429，是因为 Gemini 客户端不认识 402；消息前加 `Copilot premium quota exhausted: `。

三个来源：

1. **comet 自己的错误**：`writeError` 在 `ep` 为 `epGemini` 或 `epGeminiCount` 时用上表。翻译器的 `gemError` 也走这里。
2. **上游错误响应**（`writeGeminiFailure`）：
   - `message` 取上游体里的 `error.message`。
   - 上游体不是 JSON 时取原文，截断到 500 字节。
   - `Retry-After` 与限流头照常转发。
3. **流中途的错误**：
   - SSE 写 `data: {"error":{...}}\n\n` 后结束。
   - 数组形式追加一个 `{"error":{...}}` 元素后写 `]`。
   - HTTP 状态码已经是 200，改不了。

同账号重试的判定（OAuth 401 重换、400 清洗图片）用的是上游的原始状态码和响应体，在改写之前，所以 4.4 的表对 Gemini 入口同样适用。

### 11.11 会话键

Gemini 请求体里没有会话标识，键的来源按顺序取第一个有的：

1. 客户端头 `X-Session-Id`（与 4.3 相同）。
2. `fnv64("gemini" + 客户端模型名 + systemInstruction 值的前 2KB 原始字节 + contents 第一个元素的前 4KB 原始字节)`。

- 哈希的是客户端发来的原始字节，在翻译之前算，不依赖翻译结果。
- 只取第一个 content：它在整段对话里不变，后面的每轮都在增长。第一个 content 带大图也只读 4KB。
- 它不决定账号：账号永远是客户端自己的（见 4），带着 `reasoning_opaque` 的第 N 轮与产生它的第 N-1 轮因此总在同一账号。键只作为搜索请求的会话（见 12.3）。

### 11.12 模型列表与 `countTokens`

**模型列表**（`serveGeminiModels`）：

- 惰性渲染，每个不同的列表只生成一次。Gemini 形状的列表和按 id 的索引存在共享的 `catData.gem` 里（见 4.2），用同一份列表的所有账号共用它；列表变了，账号指向新的 `catData`，自然重新生成。并发的第一次请求用 `CompareAndSwap` 决定留哪一份。按 id 的每一行是整份列表的子切片，不另存副本。没有 Gemini 客户端时不产生任何工作。
- 只列出位掩码含 `bitChat` 的模型，因为只有它们能经本层使用。
- 每行：

```json
{"name":"models/<id>","baseModelId":"<id>","version":"<version 或 id>","displayName":"<name 或 id>",
 "inputTokenLimit":<capabilities.limits.max_prompt_tokens>,"outputTokenLimit":<capabilities.limits.max_output_tokens>,
 "supportedGenerationMethods":["generateContent","streamGenerateContent","countTokens"]}
```

- 目录行里没有的字段省略。
- 不分页，忽略 `pageSize` 与 `pageToken`，不返回 `nextPageToken`。
- 与 `/v1/models` 一样，新 token 的第一个请求在 `admit` 里同步等待目录最多 10 秒（见 4.2）。

**`countTokens`**（`handleGeminiCount`）：

- Copilot 没有计数接口（0），所以本地估算。
- `count.go` 的 `estimateGeminiTokens(b []byte) int` 复用 `stringTokens`，遍历方式与 `estimateTokens` 相同，三处不同：
  - 键为 `thoughtSignature` 的字符串不计。
  - `inlineData.data` 每个按 258 计（Gemini 单张图片的最低计数）。
  - 每个 content 加 4。
- 请求体是 `{"contents":[...]}` 或 `{"generateContentRequest":{...}}` 两种形状都直接遍历。
- 遍历时记下的上一个键是请求体的子切片，不转成 `string`，所以不随键的个数分配：`BenchmarkEstimateGeminiTokens` 59–67 µs、0 allocs。
- 返回 `{"totalTokens":N}`。读请求体失败时的状态码与 `countTokens` 以外的入口相同，见 9.2。

### 11.13 翻译器的上限（`gemini_limits.go`）

**为什么要有上限**。翻译器按元素建东西：每个 content 一条消息；每个 part 一条记录（`partRec`，688 字节）和它变成的东西（内容 part、工具调用、tool 消息）；按名字读的对象，每个成员一个 map 项；schema 的每个值一个树节点。一个元素在 JSON 里可以只有两三个字节（`{}`、`0,`），请求体预算（`COMET_BODY_BUDGET`）只记请求体和译文，记不到这些：不设上限时，一个 content 里全是 `{}` part 的 0.5 MiB 请求体就让翻译器分配 583 MiB、峰值 290 MiB。另有几处循环按朴素写法随元素数平方增长（`propertyOrdering` 的查找、tuple 各项的比较、结果与待配对调用的配对、清洗后重名的函数名），一处按路径指数展开：`items_beside_any_of` 把同一个 `items` 节点放进每个分支，每层 `{"items":X,"anyOf":[{},{}]}` 让遍历与输出翻倍。下面 1 到 4 限住元素，5 限住 schema 的工作量与写出，6 让循环是线性的。

**做法**：

1. **翻译之前先称、先数**（`readGemini`）。`handleGemini` 在模型检查之后、上下文预检与媒体下载之前调用它，超限回 400 `INVALID_ARGUMENT`，消息写明是哪一项、上限多少、怎么算的；之后的翻译（`gemBody.translate`）用它扫出的顶层片段，不再扫一遍。称和数的都是原始字节，不依赖任何合法性检查（扫描器是宽松的）：
   - `contents` 按翻译器要建的东西称重，见 2。在顶层扫描跳过它的同一遍里称：`scanGeminiTop` 是 `scanTopEnds` 去掉 `ends` 的副本，`contents` 的值改用 `skipContents`。`skipContents` 的结尾与成败和 `skipValue` 相同，此外跟踪对象与数组、键与冒号、值的起点和裸记号，认出 content 元素、它们的 `role` 与 `parts`、part 的键、part 里 `functionResponse`（两种写法）的 `parts`。依据同 11.5：没有含 `"`、`{`、`[` 的裸记号时，各种遍历看到的容器与括号计数相同，它们在被称的数组里给出的每个元素都起于这里认出的一个值；遍历中途放弃的数组照样整个计入，每个 `parts` 成员都计入，part 只要有一个重的键就算重的，所以只多不少。一个 content 只有在成员都是严格的 JSON、最后一个 `role` 原样是 `"model"` 时才当作 model 的一轮（这时翻译器读到的成员与这里相同）；否则当作另一轮，更重，它后面的 content 也不算接续。遇到怪记号（只有坏输入才有）时改用翻译器自己的读法再称（`convCountWalk`：`readContent` 的单次下降，该元素有怪记号时改用 `readContentSkipping` 的读法；翻译器读不了而停下的那个 content 不计；称过上限就停）。
   - `systemInstruction` 照 `system` 的读法（`field` 加 `forEachElem`）称。
   - `tools`、`toolConfig`、`generationConfig` 照翻译器的读法数：`normMembers` 读进 map 的对象的每个成员，读的列表的每个元素，`parseONode` 建的每个节点（深度到 64）。两种写法都算，用不到的也算（被丢弃的声明的参数，没有 JSON `responseMimeType` 时的 `responseSchema`）。数过上限就停。`tools` 的值数可以来自缓存，见 11.14。
   - 小的请求不称也不数。每个被称的值至少占两个字节，`contents` 与 `systemInstruction` 每字节最多重 5（`checkSkipContents` 在随机文档与模糊输入上检查），所以 100000 字节以内（`convCountFrom`）的请求体最重也只到上限的一半，不称；每个被数的值起于自己的一个字节，所以 `tools`、`toolConfig`、`generationConfig` 合计不到 `gemMaxSchemaValues` 字节时不数。
2. **重量**（`gemMaxConv`）。翻译器为每个元素建的东西差别很大：user 的一个 part 变成一个内容 part，model 的文本 part 只是已有消息里切片的一项，连续的 model content 并进同一条 assistant 消息（`t.lastModel`），而调用、结果和媒体要建调用记录、待配对项、名字和占位的 tool 消息。所以按要建的东西称，不按个数：

   | 元素 | 重量 |
   |---|---|
   | content | 10；紧接在一个 model content 后面的 model content 1（并进同一条消息） |
   | part | 6；model 的一轮里 2；带 `functionCall`、`functionResponse`、`inlineData` 或 `fileData`（任一写法）的 32 |
   | `functionResponse.parts` 的元素 | 同 part |
   | `systemInstruction` | 同 user 的一个 content（10，每个 part 6） |

   取值来自下面「上限内最坏的形状」的实测：在上限处，各种形状每单位重量的峰值占用在 7 到 50 字节之间，最重的是长名字的调用。SDK 的聊天助手按流式分块各存一个 model content，每个只有一个文本 part，一个分块重 3：100000 个分块的历史重 30 万（`TestGeminiChatHistoryChunks`），272000 个也在上限内。
3. **上限**。是 `gemini_limits.go` 里的常量，与 `maxSchemaDepth`、`fetchMaxFiles` 等同类，没有环境变量：

   | 常量 | 值 | 限的是 |
   |---|---|---|
   | `gemMaxConv` | 1000000 | `contents` 与 `systemInstruction` 的重量，见 2 |
   | `gemMaxSchemaValues` | 100000 | 工具对象、函数声明、读进 map 的成员、列表元素、schema 节点，合计 |
   | `gemSchemaWork` | 800000 | schema 清洗的工作量单位，见 5 |
   | `gemSchemaOutBase` | 1 MiB | schema 写出的字节：`tools` 与 `generationConfig` 的大小加 1 MiB，见 5 |

   取值的依据：12.2 里见到的最大提示词上限是 272000 token，翻译后的一个 part 至少几个 token，代理会话的调用与结果一般几十到几百 token，所以上下文满之前的长会话是几千到一两万个 part；`gemini_large_test.go` 的 1.1 MB 会话（3136 个 content、11144 个 part、120 个工具）重 292197，是 `gemMaxConv` 的 29%，用到 `gemMaxSchemaValues` 的 13%。工具方面，大的 MCP 工具 schema 是几百个节点，128 个这样的工具也在 `gemMaxSchemaValues` 之内。
4. **part 多的 content 只记前 64 个**。`readContent` 只为前 `partsKept`（64）个 part 留 `partRec`，其余读过就丢；翻译时 `contentParts`（range-over-func 的迭代器）把整个 parts 数组按第一次的读法（单次下降，或 `readContentSkipping` 的读法）再读一遍，一次一个 part 交给 `model` 与 `user`，`yield` 返回 false 时就停。同样的字节、同样的读法给出同样的 part，所以输出与全部记下时相同；代价是 part 多于 64 个的 content 多读一遍。测试用 `gemOpts.partsKept` 让每个 content 都走这条路。
5. **schema 清洗的预算**（`schemaWork`），每个请求一份，两项：
   - 工作量单位（`gemSchemaWork`）：遍历访问一个对象节点，按规则在那里读的东西算：1，加它的成员数、各成员的元素或成员数、`anyOf`/`oneOf` 各分支的成员数与类型名数，再加这些键和值的字节数除以 64（`visitCost`）；写出一个节点 1 个；`propertyOrdering` 放一个名字或属性、把分支里的属性搬到外层的几条规则搬一个成员，各 1 个；`prefixItems` 与列表形式的 `items` 合并时（`commonSchema`）为比较把各项写成字节，按节点各 1 个、每 64 字节 1 个（`compareBytes`），不记写出的字节。访问按读的宽度和字节计价，而不是每个节点一个单位，因为共享的子树里放一个大节点（长 `description`、上千个类型名的 `type` 列表、`enum`、`required`）时，按路径展开会在每条路径上读它一遍。比较用的字节按单位计、不记写出上限，因为它们不进输出，而嵌套的 tuple 每层要再比较一遍：记在写出上限上的话，约 1 MiB 的 `prefixItems` 或列表形式 `items` 的内容在 Gemini 上游就会被误拒。嵌套 k 层的 tuple 要比较 k 遍，每遍都付单位，所以一个请求为比较写的字节不超过 64 × `gemSchemaWork`（约 51 MB）：8 层 tuple 套在 4 MiB 的 `description` 上分配 72 MiB、峰值 16 MiB，照常翻译；12 层分配 96 MiB 后回 400；16 MB 的套两层就回 400，分配 61 MiB、峰值 46 MiB。黄金请求与大请求里，没有共享子树的树每个被数的值用不到 3.6 个单位，模拟的 1000 个工具（见下）3.9 个，`gemMaxSchemaValues` 个值用不到 40 万。
   - 写出的字节（`tools` 与 `generationConfig` 的大小加 `gemSchemaOutBase`）：写一个节点先扣它的字节。树写出的约等于它的大小：黄金请求与大请求最多 1.00 倍，模拟的 1000 个 GitHub 风格、多联合的工具（1.6 MB，Gemini 的规则改写了其中很多形状）0.85 倍（`TestSchemaBudgetsRealisticTools`），真实的大工具集上测得 0.7–1.1 倍。改写按节点加字节（补 `type`、拆成 `anyOf`），节点数又受 `gemMaxSchemaValues` 限制，所以多出的不随大小增长，加上的 1 MiB 给它和小请求里共享子树的展开留余地。规则不读的字节（`default` 与 `examples` 里三层以下的标量）访问时不计价，只有这一项限住它们。按大小的倍数给就会随请求体放大：4 倍时，两层 `{"items":X,"anyOf":[{},{}]}` 套在 8 MB 的深处标量上能写出 32 MB，没有超过 `2 × COMET_MAX_BODY`，照样发给上游，而请求体预算只记了 8 MB。基数再大则小请求能写出的也跟着大（66 KB 的请求体在 4 MiB 的基数下回 400 之前分配 22 MB，1 MiB 时 6.7 MB）。代价：多写出的字节（减去清洗丢掉的）超过 1 MiB 时回 400，比如 `anyOf` 的两个分支都是数组、旁边的 `items` 有 1 MiB 以上。

   用完任何一项，遍历与输出都停下，翻译器回 400，消息里有两项上限。单位要能限住时间，一次访问做的事就不能多于它算的：规则在原处比较字符串，要解码的只解码一次（`onode.str` 记下结果，节点的 `raw` 不会变）；`enum`、`required` 只在真有元素要去掉时才建新的列表；类型名在原处读（`typeVals`），不建列表。共享的节点不做记忆，只计价，所以输出与不计价时逐字相同。
6. **循环是线性的，顺序与朴素写法相同**：
   - `propertyOrdering`：已放下的名字记进集合。列了两次的名字出现两次。
   - `commonSchema`：按各项写出的字节去重用集合，保留每种第一次出现的位置。为比较写出的字节放在一块复用的缓冲里，按单位计（见 5），不记写出上限。
   - 配对：`pendQueue` 只给配上的调用打标记，队首下标跳过已配上的；待配对超过 16 个时，按 id、按名字、按「名字且客户端没给 id」各建一张表，每张是按出现顺序穿起来的链，取第一个没配上的。规则与 11.5.5 相同。
   - `nameMap`：带后缀的名字是「截短的前缀 + `_` + 数字」，前缀按数字的位数截（64 减 1 再减位数），所以截短前不同的名字可能共用后缀。按（前缀，位数）记下一个值得试的数字：名字只增不删，这个位数下比它小的数字都被占着（不论被哪个名字占），从那里试起与从 `_2` 试起结果相同。

**实测**（`stripParts`，上游 `gemini-x`；峰值是 `GOGC=10` 下每 100 µs 采样的堆对象字节数，取三次中最小）。构造的输入：

| 请求 | 结果 |
|---|---|
| 11 层 `{"items":X,"anyOf":[{},{}]}`、叶子是 64 KiB `description`，66 KB | 400，2 ms，分配不到 0.1 MiB |
| 14 层、8 KiB `description`，8.5 KB | 400，9 ms，0.2 MiB |
| 14 层、1000 个类型名，9.3 KB | 400，36 ms，0.2 MiB |
| 6 层、90000 个类型名，0.8 MB | 400，0.11 s，13.7 MiB |
| 14 层、1000 个 `enum` 值 / `required` 名 | 400，12 / 11 ms，0.2 MiB |
| 25000 / 100000 个流式分块的历史 | 通过，13 / 56 ms，分配 3.0 / 12.9 MiB，峰值 1.7 / 6.4 MiB |
| 2500 / 5000 个截短后同前缀的函数名 | 29 / 69 ms，15 / 31 MiB |
| 49990 个 64 字符名的调用 | 400（重 160 万） |
| 两层 `{"items":X,"anyOf":[{},{}]}` 套在长属性名、`default` 或 `examples` 深处 8 MB 的标量上 | 400，8 ms，分配 7.6 MiB |
| 同上，16 MB | 400，16–20 ms，15.3 MiB（写出第一份后停下） |

超限的请求在称完之后回 400，翻译器没有分配；整个 `ServeHTTP` 分配 9.6 KB（`TestGeminiOverLimitServed`，786 KB 的请求体）。上限内最坏的形状：

| 请求（重量都在 1000000 以内） | 请求体 | 分配 | 峰值 | 译文 | 耗时 |
|---|---|---|---|---|---|
| 31249 个 256 字符名的 `functionCall`，都没有结果（名字截到 64，每个补一条占位 tool 消息） | 8.8 MiB | 89 MiB | 48 MiB | 10.9 MiB | 0.25 s |
| 同上，64 字符名 | 3.1 MiB | 106 MiB | 46 MiB | 10.9 MiB | 0.24 s |
| 同上，480 字符名 | 15.2 MiB | 90 MiB | 43 MiB | 10.9 MiB | 0.26 s |
| 31249 个 480 字符名的 `functionResponse`，都没有对应的调用 | 15.3 MiB | 91 MiB | 46 MiB | 15.5 MiB | 0.22 s |
| 一个 16 MB 的属性名（键解码成字符串） | 15.3 MiB | 46 MiB | 46 MiB | 15.3 MiB | 0.05 s |
| 参数 schema 写到上限：14.9 MB 的 `default`，加一层图套在 0.95 MB 的 `default` 上（写两份） | 15.2 MiB | 48 MiB | 34 MiB | 16.0 MiB | 0.03 s |
| 35714 轮 user 与 model 的文本交替 | 2.7 MiB | 62 MiB | 33 MiB | 2.2 MiB | 0.09 s |
| 一个 model content 里 499995 个 `{"text":"x"}` | 6.2 MiB | 62 MiB | 31 MiB | 0.5 MiB | 0.21 s |
| 一个 user content 里 166665 个 `{"text":"x"}` | 2.1 MiB | 72 MiB | 31 MiB | 4.3 MiB | 0.10 s |
| 31249 个短名的 `functionCall` | 1.3 MiB | 71 MiB | 28 MiB | 5.7 MiB | 0.17 s |
| 62500 个 user content | 2.3 MiB | 51 MiB | 28 MiB | 1.8 MiB | 0.07 s |
| `systemInstruction` 里 166662 个 part | 2.1 MiB | 60 MiB | 24 MiB | 0.8 MiB | 0.12 s |
| 333330 个流式分块 | 14 MiB | 41 MiB | 20 MiB | 1.6 MiB | 0.17 s |
| 15624 个调用和倒序的结果 | 1.5 MiB | 40 MiB | 16 MiB | 2.3 MiB | 0.11 s |
| 31249 个 `{"fileData":{}}` | 0.5 MiB | 23 MiB | 8 MiB | 1.9 MiB | 0.04 s |
| 49980 个属性的参数 schema（10 万个节点） | 1.3 MiB | 30 MiB | 19 MiB | 1.3 MiB | 0.15 s |
| `enum` 里 99980 个字符串 | 0.4 MiB | 21 MiB | 12 MiB | 1.0 MiB | 0.06 s |
| 用完 `gemSchemaWork` 的图（上面各种叶子） | 2.5 KB–0.8 MB | 0.1–14 MiB | 0.1–11 MiB | 400 | 2–114 ms |
| 超过写出上限的图（两层套在 16 MB 的标量或键上） | 15.3 MiB | 15.3 MiB | 15.3 MiB | 400 | 16–23 ms |

表里的峰值在 `GOGC=10` 下测，接近活着的对象，是这个请求至少要的。默认的 `GOGC=100` 下，垃圾回收之前死掉的对象也还在堆上，最重的几行更高：64 / 256 / 300 / 480 字符名的 `functionCall` 58 / 51 / 53 / 60 MiB，480 字符名的 `functionResponse` 58 MiB，写到上限的 schema 34 MiB；按另一种测法，300–480 字符名的 `functionResponse` 是 64–71 MiB。与 GC 无关的上界是分配的总量：上限内最多约 106 MiB（64 字符名的调用）。所以上限内一个请求的翻译最坏分配约 106 MiB，峰值在 48 MiB（只算活的）到 71 MiB 之间，最重的是很多长名字的调用与结果，schema 一侧最多约 46 MiB。

模拟的 1000 个 GitHub 风格、多联合的工具（1.6 MB，91091 个值，`TestSchemaBudgetsRealisticTools`）照常翻译：上游是 Gemini 时用 354999 个单位（预算的 44%），写出 0.85 倍；别的上游 332089 个、0.84 倍；整个请求 0.12 / 0.09 s，分配 27 / 25 MiB，峰值 4.7 MiB。

| 循环（整个请求的翻译） | 实测 |
|---|---|
| `propertyOrdering`，16000 个属性 | 44 ms |
| `prefixItems`，8000 项 | 22 ms |
| 16000 个调用，结果倒序 | 超过重量上限，回 400；上限内最多的 15624 个 109 ms、40 MiB |
| 4000 个截断后同名的函数 | 26 ms，9.8 MiB |
| 18 层 `{"items":X,"anyOf":[{},{}]}` | 400，0.11 s，1.3 MiB |

正常请求的代价：100000 字节以内的请求体不称不数，走与没有上限时同样的扫描（每个请求都称会让 1KB 的翻译慢 6–14%）。更大的要称：`BenchmarkServeReal` 的 Gemini 5MB 档多约 1.3 ms（6.9%），`skipContents` 占这个请求 CPU 的 13%，大部分是 `skipValue` 也要做的 `skipString`；`BenchmarkGeminiTranslateToolJSON`（1 MB 的工具调用会话）多 4.5%；100KB 与 1KB 档在噪声以内。allocs/op 不变，B/op 多 8 字节。

**不做的**：

- 翻译器的占用不记进 `COMET_BODY_BUDGET`。上限保证每个请求有界（最坏分配约 106 MiB，峰值 48–71 MiB，见上），并发请求的总量仍只由请求体预算间接限制：请求体预算同时放进的四个 16 MiB 请求，翻译器另外最多约占 4 × 71 MiB。
- 翻译不能中途取消；有了上限，最坏是几百毫秒。
- `propertyOrdering` 重排后 `properties` 的键索引（`onode.ix`，32 个键以上才建）不更新。现有规则对重排过的 `properties` 只问某个键在不在、只追加新键，结果不受影响。

### 11.14 工具翻译的缓存（`gemini_toolcache.go`）

agent 每轮都带同一个 `tools` 数组，翻译这种请求的时间大多花在它上面：数它的值（11.13）、解析、清理并写出每个声明的 `parameters`。`BenchmarkGeminiTools`（`toolcache_bench_test.go`，`realisticTools` 生成的工具加一段三条消息的对话，arm64，GOMAXPROCS=4，每格取 3 次的中位数）：

| tools | 上游 | 不用缓存 | 未命中 | 命中 |
|---|---|---|---|---|
| 50 个，81 KB | gemini-2.5-pro | 4.77 ms，1.22 MB | 4.86 ms，1.30 MB | 0.23 ms，0.11 MB |
| | gpt-5 | 3.48 ms，1.12 MB | 3.44 ms，1.19 MB | 0.22 ms，0.11 MB |
| 100 个，157 KB | gemini-2.5-pro | 10.5 ms，2.27 MB | 10.6 ms，2.41 MB | 0.42 ms，0.20 MB |
| | gpt-5 | 7.85 ms，2.06 MB | 7.96 ms，2.20 MB | 0.42 ms，0.20 MB |
| 200 个，315 KB | gemini-2.5-pro | 21.9 ms，4.81 MB | 22.6 ms，5.09 MB | 0.89 ms，0.40 MB |
| | gpt-5 | 16.5 ms，4.35 MB | 16.7 ms，4.62 MB | 0.87 ms，0.40 MB |
| 300 个，466 KB | gemini-2.5-pro | 33.1 ms，7.27 MB | 32.9 ms，7.67 MB | 1.30 ms，0.60 MB |
| | gpt-5 | 24.5 ms，6.61 MB | 24.8 ms，7.00 MB | 1.31 ms，0.59 MB |

三列：不用缓存（`noToolCache`）、每个请求前清空缓存（未命中，翻译并存下）、命中。不论用不用缓存，声明的 schema 都写进同一个缓冲，输出按算好的大小一次分配。

不带工具的同一段对话约 6 µs。命中时还剩的是顶层扫描、对 `tools` 的 SHA-256 和输出的拷贝；未命中比不用缓存多的是 SHA-256 和存一份拷贝。

**存什么**：一个 `tools` 的所有函数声明翻译成的东西（`toolDecls`）：每个声明的原名、描述在 `tools` 里的位置（相对于 `tools` 的开头）、清理并写好的 `parameters`；第一个内置工具、有没有搜索工具、清理没有收敛的函数，以及这一遍用掉的 schema 工作量（单位数与写出的字节）。另外存 `tools` 的值数（11.13 的计数，最多数到上限加一）。它们只取决于 `tools` 的字节，声明还取决于是否套用 Gemini 的规则（上游模型以 `gemini` 开头），所以一项里有两格。每个请求自己的部分在命中之后照常做：`toolConfig`（允许的函数、模式）、搜索工具的模拟、上游的函数名。上游的名字按声明的顺序交给 `t.names`，与不用缓存时同一个顺序，所以历史里的调用改名的结果相同。

**键**：`tools` 字节的 SHA-256，`readGemini` 算一次，与 `imgCache`、`convCache` 一致。只缓存 1 KiB 到 4 MiB 的 `tools`：更小的翻译只要几十微秒，更大的一项会占去缓存的八分之一。

**上限照旧按请求算**（11.13）：

- 值数：先取 `tools` 的（缓存里有就用缓存的），再接着数 `toolConfig` 和 `generationConfig`。`valueCount` 依次数、过了上限就停，所以结果和三者一起数的相同。
- schema 工作量：命中时照样扣掉这一遍当初用掉的单位数和字节数，所以一个请求过不过、`responseSchema` 还剩多少，都不取决于缓存。请求剩下的预算不够扣时（字节的预算随 `generationConfig` 的大小变），不用缓存，重新翻译，在不用缓存时会用完的地方用完、回同样的 400。只存没有用完预算的翻译。
- 清理不收敛的日志每个请求照样记，命中也记。

**上界与并发**：全部项最多 32 MiB（按存下的 schema 字节、声明记录、名字和 `toolDecls` 本身算，每项另加项本身、链表元素和它在 map 里的份额，共 208 字节；`TestToolCacheBytesAccounted` 量得 1024 个小项记的字节是它们占的堆的 0.98，16 个各 20 个真实工具的项 1.00）、1024 项，一项（两格合计）最多 4 MiB；超出时淘汰最久没用的。项一经放入只读；锁只在查找和放入时持有，数值和翻译都不持锁。两个请求同时对同一组 `tools` 未命中时都翻译，先放进去的留下。

`/stats` 的 `tool_schema_cache`：`hits`、`misses`（有键的请求重新翻译了工具，包括预算不够扣的）、`evictions`、`entries`、`bytes`。没有配置项，缓存一直开着。

**测试**（`gemini_toolcache_test.go`）：`TestToolCacheMatchesFresh` 是差分测试：600 组随机的工具，每组 3 个随机请求（随机的 `toolConfig`、`generationConfig`、`responseSchema`、上游模型、搜索模拟），用缓存翻译两遍、不用缓存一遍，输出、结果、错误和日志都要逐字相同（1800 个请求里约 400 个回错误）；固定的用例有只在结尾不同的工具、只在 Gemini 规则下超出工作量的 18 层图、超出上限的 10 万个值。`TestToolCacheChargesBudget` 让工具用掉约 90% 的单位数，再加一个超出剩余单位的 `responseSchema`，命中时照样回 400；又让工具写出的字节只在带 1 MiB 的 `generationConfig` 时放得下，不带时不命中、回 400。其余测试分别检查值数、LRU、字节上界、并发、每个请求的日志和 `/stats`。

### 11.15 性能与内存

**透传路径上的成本**：`ServeHTTP` 上没有 Gemini 的指令；`dispatch` 两处指针判空；`buildHeaders` 一处指针判空；`relay` 一处接口判空。凭据提取与 `scanRequest` 与 Gemini 无关。

**请求翻译**：

| 项目 | 数字 |
|---|---|
| 遍历 | 顶层扫描跳过 `contents` 一遍（同时称重，11.13），翻译时单次下降再读一遍（11.5）；大字段靠 `skipString` 跳过，原样拷贝一次 |
| 上限 | 翻译前称出 `contents` 的重量、数出工具与 schema 的值，超限回 400；上限内翻译器最坏分配约 106 MiB，峰值 48–71 MiB（看 GC 与测法，11.13） |
| part 记录 | 每个 content 最多记 64 个 `partRec`，多的翻译时再读一遍（11.13） |
| 输出缓冲 | `getBuf(len(in) + len(in)/8 + 4096)`，不够时追加增长 |
| 输出上限 | `2 × COMET_MAX_BODY`，超过回 413。最坏情况是全是需要转义的 `args`，输出接近输入的两倍 |
| 峰值占用 | 翻译期间输入加输出两份，都记在 `COMET_BODY_BUDGET` 里；翻译结束立即归还输入 |
| 在途占用 | 一份翻译后的请求体，与透传路径相同，同样在收到 2xx 响应头后释放 |
| 建树 | 只有 `tools` 与 `responseSchema`，标量指向原缓冲不拷贝；节点数与清洗工作量有上限（11.13）；同一个 `tools` 的翻译结果缓存（11.14） |

**响应翻译**：

| 项目 | 数字 |
|---|---|
| 每条 Gemini 流的额外内存 | 约 20KB：16KB 输出缓冲、半行缓冲、状态结构、工具调用累加器 |
| 文本 delta | 零分配；每个 choice / delta / 工具调用对象只扫一遍（`fields`） |
| 跨块的半行 | 留在 `gemStream.line` 里，不另分配；黄金输出 `testdata/gemini_golden/stream.txt` |
| 写出 | 每次上游读取一次写出和一次 flush，与透传相同 |
| 非流式 | 响应体读入一个池化缓冲，上限 `COMET_MAX_BODY` |

**基准**：

| 基准 | 看什么 | 实测（条件见 6.7） |
|---|---|---|
| `BenchmarkGeminiTranslate`（`bench_test.go`），分 1KB、100KB、5MB（含 base64 图片）三档，不带工具 | 耗时与 allocs/op；5MB 档以 GB/s 计 | 1KB 8.4–8.9 µs，4297 B / 28 allocs（其中一个是存 part 记录的临时切片）；100KB 27 µs；5MB 1.22–1.30 ms（约 4.2 GB/s，请求体几乎全是一张图片，是最好情况） |
| `BenchmarkGeminiTranslateToolJSON`（`gemini_perf_test.go`，1MB，工具结果是多键 JSON 对象） | 记录 allocs/op 作为基线 | 6.0–6.1 ms / 0.82 MB / 6.3k allocs |
| `BenchmarkGeminiTools`（`toolcache_bench_test.go`，真实形状的工具集） | 工具翻译与缓存 | 见 11.14 |
| `BenchmarkGeminiStreamText`（`bench_test.go`，每块 200 字节的文本 delta） | 每事件 0 allocs | 0.67–0.71 µs，0 allocs |
| `BenchmarkGeminiStreamSplit`（`gemini_perf_test.go`，事件跨两次上游读取） | 每事件 0 allocs | 0.69 µs，0 allocs |
| `BenchmarkRelaySSE` | 透传经 `streamFilter` 接口后仍为每块 0 allocs | 见 6.7 |

### 11.16 配置、日志、指标

**配置**：本层没有自己的环境变量（11.13 的上限是代码里的常量）。端点始终可用，没人用时零成本。客户端同样把 GitHub token 当 API key，只是多两种写法（见 11.2）。用到的现有配置：

| 配置 | 在本层的作用 |
|---|---|
| `COMET_MODEL_MAP` | Gemini 模型名到 Copilot 模型名的别名 |
| `COMET_STRIP_PARTS` | 不支持的 part 是换成占位文本还是回 400 |
| `COMET_KEEPALIVE`、`COMET_STREAM_IDLE_TIMEOUT` | 保活与空闲超时 |
| `COMET_MAX_BODY`、`COMET_BODY_BUDGET` | 输入、翻译输出、非流式响应的上限 |

**访问日志**：

```
ts=... id=... ep=gemini model=gemini-2.5-pro up_model=gemini-3-pro-preview acct=ab12cd34 status=200 tries=1 stream=1 init=agent ttfb_ms=412 dur_ms=8731 in=18234 up_in=17902 out=40211 in_tok=5120 out_tok=803
```

- `ep=gemini` 或 `ep=gemini_count`。
- `up_in`：翻译后发往上游的字节数，只在 Gemini 入口出现。
- `in_tok` 与 `out_tok` 直接取转码器记下的 `gemUsage`，不扫尾窗口。
- `out` 是写给客户端的字节数，即翻译后的。
- 流中途的错误记在 `err=` 里，`status` 仍是 200。
- schema 清洗到轮数上限仍有命中时，单独记一条事件日志，带函数名和规则名。

**指标**：`comet_requests_total{endpoint="gemini",...}`，没有本层专用的指标。工具翻译的缓存在 `/stats` 里（11.14）。

### 11.17 测试

全部用标准库，不联网。假上游的目录（`testModels`）里，`gemini-x` 只列 `/chat/completions`，`gpt-x` 只列 `/responses`。

**请求翻译**（`gemini_test.go`）。翻译结果解码后按 JSON 值检查，确定性另做字节级比较：

| 测试 | 覆盖 |
|---|---|
| `TestGeminiBasicMapping`、`TestGeminiSnakeCaseAndModelSpecific` | `systemInstruction` 多个 part 的连接；采样参数、`topK` 丢弃、`stopSequences` 是列表、`thinkingBudget` 到 `reasoning_effort`、流式的 `stream_options`；snake_case 键；`reasoning_effort` 在 gemini 与非 gemini 上的夹取；`max_completion_tokens` 的模型前缀 |
| `TestGeminiParts`、`TestGeminiInlineImageWithoutMime` | 图片转 data URL 且 base64 不变、`text/*` 解码、pdf 与 `fileData` 在 `StripParts` 两种取值下的结果（400 的消息带 part 下标）；没有 mime 的 `inlineData` |
| `TestGeminiRejects` | `candidateCount:2`、`cachedContent`、只有内置工具、`responseModalities` 含 `IMAGE`、不支持的 `responseMimeType`、不是请求的请求体都回 400；内置工具与函数并存时丢内置 |
| `TestGeminiToolsAndConfig` | 两种参数键、函数名清洗与 `gemReq.names`、A 层与 B 层清洗、`allowedFunctionNames` 过滤工具、`toolConfig` 的各种模式、没有工具时不发 `tool_choice` |
| `TestGeminiToolHistoryAndSignature`、`TestGeminiPairingEdgeCases` | 调用与结果配对、签名变成 `reasoning_opaque`、tool 消息的内容、`initiator`；同一输入翻译两次字节相同，历史末尾追加一轮后前缀不变；客户端 id、缺结果补占位、孤立结果转文本、结果乱序 |
| `TestGeminiToolResultDataURLImages`、`TestGeminiToolResultDataURLLiteralsKept`、`TestFunctionResponseFileParts` | 工具结果里解码出真实图片头的 data URL 作为图片发送，其余（源码里的 data URL 字面量等）原样保留；`functionResponse.parts` 里的文件转成文字挪到 user 消息 |
| `TestGeminiJSONOutputHint` | Gemini 模型上 JSON 要求写进 system、`response_format` 照发；别的模型不写 |
| `TestGeminiTailFixes` | 只有图片时补 `.`；末尾 assistant 在 gemini 模型上补 `Continue.`、在其它模型上不补 |
| `TestGeminiSessionKey` | 多轮增长后键不变；改第一个 content 后键变 |
| `TestGeminiBuiltinToolErrorStable`、`TestGeminiMaxOutMatchesScan`（`gemini_maxout_test.go`） | 内置工具报错的名字是确定的；`gemResult.maxOut` 与对译文的扫描一致 |
| `TestAppendIDMatchesQuoteJSON`、`TestToolTextExtractCommutesWithQuoting`（`gemini_perf_test.go`） | `appendID` 与 `json.Marshal` 一致；在原始字节上找 data URL 与在转义后的文本上找结果相同 |

`FuzzGeminiTranslate`：对任何合法 JSON 输入不 panic，成功时输出能通过 `json.Valid`。

**黄金输出**：

- `TestGeminiGolden`（`gemini_golden_test.go`，`testdata/gemini_golden/golden.txt`）：其它测试喂给翻译器的全部请求体（存在 `testdata/gemini_golden/captured`）、基准与预算测试的请求体形状、翻译器区分的各种情形的手写变体，以及它们的随机字节变异，各用四组选项（`plain`、`strip`、`attach`、`media`；变异只用两组）翻译，记录输出（长的记 sha256）、`gemResult` 的字段和错误，共 5768 条。翻译器的计算方式变了，记录必须不变；只有要改输出时才用 `COMET_UPDATE_GEMINI_GOLDEN=1` 重新生成。
- `TestWalkersMatchSkippingPrimitives`（`gemini_walk_test.go`）：单次下降与按键逐层读取给出相同的片段。
- `TestGeminiStreamGolden`（`gemini_resp_golden_test.go`，`testdata/gemini_golden/stream.txt`）：手写的上游 chat 流（`text`、`reasoning`、`tools`、`tools-noid`、`dup-keys`、`spaces`、`malformed`、`error`、`no-done`、`two-choices`）及其随机变异，在四种请求状态（SSE；数组形式、要求思考且有改名的函数；收集模式；联网搜索）下整块喂入一次、按随机位置切开喂入一次，两种喂法的输出必须相同，且与记录一致。

**响应翻译**（`gemini_test.go`）：

- `TestGeminiStreamTools`、`TestGeminiStreamToolsSentWhenComplete`、`TestGeminiStreamToolsHeld`、`TestGeminiStreamToolsHeldThenFlushed`：工具调用的累加与及时发出，排在未完成调用后面的完整调用等着，签名只用一次。
- `TestGeminiStreamToolsArgSplits`：一段带转义、括号和非 ASCII 字符的参数在每一对字节位置切成三段喂入，调用都在参数闭合的那一块发出，且只发一次。
- `TestGeminiStreamSignatureWithoutTools`：没有调用时签名落在结束块的空文本 part 上。
- `TestGeminiStreamEndings`：截断（没有 finish 也没有 usage）输出 `UNAVAILABLE` 错误事件、空 `choices` 加 usage 输出 `promptFeedback`、上游的 `error` 块。
- `TestGeminiConvertJSON`：`gemConvertJSON` 的字段映射，opaque 分别落在调用 part 和文本 part 上。
- `TestGeminiCometVersion`：每个响应对象都带 `cometVersion`。
- `TestSchemaRules`：A 层与 B 层规则的「改前、改后」用例（包括规则互相触发的组合、属性名恰好叫 `enum` 的情形，以及抓包回放里被拒、改写后回 200 的形状），每个用例再清洗一次没有改动；非 gemini 模型不跑 B 层。

**假上游集成测试**（`gemini_test.go`、`keepalive_test.go`，用现有的 `harness`）：

| 用例 | 断言 |
|---|---|
| 签名往返（`TestGeminiEndToEndSignatureRoundTrip`） | 第一轮流式：上游发带 `reasoning_opaque:"OPQ1"` 的调用，客户端收到的 `functionCall` part 带 `thoughtSignature:"OPQ1"` 和上游的 id。第二轮客户端回带这段历史加 `functionResponse`：假上游录到的请求体里 assistant 消息有 `reasoning_opaque:"OPQ1"`，`tool_calls[0].id` 与 tool 消息的 `tool_call_id` 等于第一轮的 id。上游收到的 `Accept` 按流式与否设置，`X-Initiator` 第一轮是 `user`、第二轮是 `agent`，`x-goog-api-key` 没有转发；非流式的响应带 `Content-Length` |
| 错误改写（`TestGeminiErrors`） | 上游 400 带 OpenAI 形状的错误体，客户端收到 Gemini 形状且 `status` 为 `INVALID_ARGUMENT`；402 变 429 `RESOURCE_EXHAUSTED`；上游 429 原样以 429 返回 |
| 凭据、模型列表、`countTokens`（`TestGeminiAuthModelsCount`） | `?key=`、`Authorization` 等写法的 GitHub token 都通过，不是 GitHub token 的值回 401，日志里不出现 token；`/v1beta/models` 是 Gemini 形状且不含 `gpt-x`；`/v1/models` 带 Gemini 凭据时是 Gemini 形状，否则是 OpenAI 形状；单个模型的 200 与 404 `NOT_FOUND`；`countTokens` 返回 `totalTokens` |
| 输出形式与保活（`TestGeminiStreamArrayAndKeepalive`） | 数组形式是合法 JSON；上游块间隔超过保活周期时，SSE 里出现空文本块而不是注释行 |
| 保活（`keepalive_test.go`） | 上游每 3 毫秒发一块不显示的 `reasoning_text`、或参数慢慢写完的工具调用（开与不开联网搜索），持续十来个保活周期：客户端约每个周期收到一个保活，最长等待不到 6 个周期，流不被空闲超时切断，调用完整发出一次；要求思考时推理就是输出，不加保活；结束块之后上游扣着连接不发、错误事件之后上游还在发，都不再有保活；上游完全安静而保活在发时，空闲超时照样切断 |

**上限与线性循环**（`gemini_limits_test.go`、`gemini_large_test.go`，见 11.13）：

- `skipContents` 的结尾与成败和 `skipValue` 相同；没有怪记号时称出的不少于翻译器读到的（`translatorWeight` 照 `contents` 的循环用 `readContent`、`contentParts`，按翻译器看到的 role 与连续的 model 轮称），`convCountWalk` 在任何输入上也不少；两者每字节都不超过 5。输入是带随机片段的 Gemini 形状文档（含连续的 model 轮、转义的 role、不是严格 JSON 的 content）、`walkRandDoc` 与黄金请求体，另有模糊测试 `FuzzSkipContents`。`scanGeminiTop` 与 `scanTop` 的结果相同。
- 每个称重的位置与重量（user 与 model 的 part、两个 `parts` 成员、接续的 model 轮、不是对象的 content、转义的 role、不严格的 content、调用、媒体、`functionResponse.parts`、`systemInstruction`、怪记号）在几个大小上的重量与表中一致，在上限处通过，重一点回 400；每个计数位置（`default`、`enum`、声明、工具、`generationConfig` 的成员、`allowedFunctionNames`）在上限处通过，多一个回 400（`TestGeminiLimits`）。`valueCount` 数出的值不超过所数片段的字节数（`TestValueCountAtMostBytes`）。
- 超限的请求经 `ServeHTTP` 回 400 `INVALID_ARGUMENT`，消息与上限一致，上游收不到请求，整个请求分配不到 64 KiB（`TestGeminiOverLimitServed`，786 KB 的请求体）。
- 上限处翻译的分配量按单位限定（每单位重量 2 到 128 字节，因形状而定）：GC 关闭时分配量也是峰值占用的上界；四倍上限的请求分配不到 4 KiB（`TestGeminiTranslateAllocAtLimits`）。100000 个流式分块的历史重量不到上限的三分之一，翻译成一条 assistant 消息，分配不到 32 MiB（`TestGeminiChatHistoryChunks`）。
- `partsKept` 取 -1（一个不留）、1、3 时全部黄金记录与默认值下相同，一个不留时大请求的记录也相同（`TestGeminiGoldenStreamed`）。
- `propertyOrdering` 与 `prefixItems` 在 40000 个属性或项上用的工作量单位不超过每个 8 个（`TestSchemaRuleLoopsLinear`）；18 层的图回 400，分配不到 64 MiB（`TestSchemaWorkBounded`）；叶子是 8 KiB 或 64 KiB 的 `description` 或属性名、1000 个类型名（含转义的）、`enum` 值或 `required` 名的图回 400，分配不到 8 MiB，单独清洗这样的叶子用的单位不少于它的宽度（`TestSchemaWorkBoundedWideNodes`）；两层的图套在 4 MiB 的长键、`default` 或 `examples` 深处的标量上回 400，写出一份后停下，分配不超过写出上限的 5 倍（长键要解码、为加引号复制一份、再写进增长中的输出，实测 3.6 倍；`TestSchemaWriteBounded`）；模拟的 1000 个 GitHub 风格、多联合的工具对 Gemini 与别的上游都能翻译，单位用不到预算的一半（按工具数折算，`-race` 下的 100 个也查），写出的不超过工具的大小（`TestSchemaBudgetsRealisticTools`）；三种 tuple 形状（760 个工具各 12 个坐标对、60 个工具各一对 100 个属性的对象、300 KB 的 `description` 套在 4 层 tuple 里）在 Gemini 上游照常翻译，写出的是大小的 1.00–1.06 倍（`TestSchemaTupleCompareNotWritten`：比较的字节记在写出上限上时它们会回 400）。
- `pendQueue` 对随机操作序列给出与扫描队列相同的配对（`TestPendQueueMatchesScan`），15000 个倒序的结果（按名字、按 id 各一次）看过的调用不超过结果数的 4 倍，实测每个结果 1 个（`TestPairLinear`）；`nameMap` 与从 `_2` 试起的结果相同，随机名字里有截短后与别的名字同前缀的（`TestNameMapMatchesScan`），4000 个同名的函数、4000 个只在截短处之后不同的函数各分配不到 8 MiB（`TestNameMapLinear`）。
- 一个 1.1 MB 的长会话（3136 个 content、11144 个 part、120 个工具，含 300 个并行调用的一轮）和一个 400 个字段的 `responseSchema` 在四组选项下的记录与一个固定的哈希逐字相同，哈希取自没有上限、没有这些线性结构的翻译器（`TestGeminiLargeRequestUnchanged`）。

工具翻译的缓存的测试见 11.14。

---

## 12. 可选功能

适用于 Copilot 的几项可选处理，每项都有独立开关。完整的变量表以 docs/configuration.md 为准，本节只记设计取舍和实测结果。

### 12.1 默认开启的判断标准

默认开启要同时满足三条：行为确定；不依赖 comet 二进制之外的东西（外部程序、外网访问、额外额度）；能修好原本会失败的请求。

| 功能 | 默认 | 依据 |
|---|---|---|
| `COMET_CONTEXT_ERRORS` 超长报错改写 | 开 | 只改写报错，三条都满足 |
| `COMET_DOCX_TEXT` Word 转文本 | 开 | 纯 Go 实现，原本只会得到占位说明 |
| `COMET_STREAM_EARLY_COMMIT` 提前提交 | 开（20 秒） | 只影响 20 秒内没回响应头的流，见 12.7 |
| `COMET_TOOL_RESULT_IMAGES` 工具结果里的图片 | 开 | 纯翻译修正，见 12.7 |
| `COMET_IMAGE_SHRINK` / `COMET_IMAGE_TRIM` / `COMET_IMAGE_CLEAN` 图片处理 | 开 | 纯 Go 标准库实现，只在请求原本会被拒时才动，见 12.6 |
| `COMET_CONTEXT_CHECK` 本地预检 | 关 | 估算不精确，目录上限也不严格，见 12.2 |
| `COMET_VIDEO_FRAMES` 视频抽帧 | 关 | 依赖宿主机的 ffmpeg，耗 CPU |
| `COMET_SVG_RENDER` SVG 渲染 | 关 | 依赖带 librsvg 的 ffmpeg；小 SVG 转文本不需要开关 |
| `COMET_FETCH_URLS` 下载链接 | 关 | 会去访问客户端指定的地址 |
| `COMET_WEB_SEARCH` 联网搜索 | 关 | 每次搜索都额外消耗额度和时间 |
| `COMET_LOG_FILE` 日志文件 | 不写文件 | stderr 交给 journald 或容器运行时管；指定文件后按大小轮转（64 MiB × 5 份），见 12.9 |

### 12.2 超长上下文

- Copilot 自己统计 token：`gpt-4.1` 收到 18 万 token 的请求，0.9 秒返回 `400 {"error":{"message":"prompt token count of 180009 exceeds the limit of 64000","code":"model_max_prompt_tokens_exceeded"}}`。Responses 接口的报错格式相同（`gpt-5.4-nano`，上限 272000）。
- `claude-haiku-4.5` 的目录上限写的是 `max_prompt_tokens` 128000，`/v1/messages` 实际接受了 180008 token 并正常作答，说明目录上限不是硬限制。所以本地预检默认关闭。
- 图片数量也不受目录限制：`gpt-4.1` 目录写 `max_prompt_images` 为 1，发 3 张照样返回 200；`gemini-3.8-flash` 写的是 10，发 12 张也返回 200。因此不在本地拦图片数量。
- 改写目标：OpenAI 用 `context_length_exceeded`（Codex 靠这个错误码触发压缩），Anthropic 用 `prompt is too long: N tokens > M maximum`，Gemini 用 `The input token count (N) exceeds the maximum number of tokens allowed (M).`。

### 12.3 联网搜索

- **Gemini 入口**：请求里有 googleSearch 时，注入函数 `web_search(query)`；如果客户端已经有同名函数，注入的改名为 `comet_web_search`。上游一律走流式。
- **拦截时机**：在 gemStream 的 `flushCalls` 处判断。一轮只调用了搜索函数时，把这些调用连同本轮正文和 `reasoning_opaque` 存进 `searchRound`，不发给客户端，状态记为 `gsRound`。如果同时有客户端自己的函数调用，就丢弃搜索调用，只把客户端的调用交给客户端。超过轮数上限的搜索调用也丢弃。
- **下一轮请求**：在译文 `messages` 数组的末尾（`msgsEnd`）插入一条 assistant 消息（正文、`tool_calls`、`reasoning_opaque`）和对应的 tool 结果，用同一个账号（客户端自己的）重发，签名只在这个账号上有效；`X-Initiator` 设为 `agent`。发送走 `sendSide`：只接受 2xx，401 时重换一次 token（OAuth），其它失败不换号。请求体交由搜索循环持有，每一轮换一个新的 bodyBuf，计入请求体预算（见 6.2）。
- **下一轮申请不到预算**：等待 5 秒后仍不够（或新请求体比整个预算还大）时，不再发下一轮。非流式客户端还没收到任何响应，回 503、`Retry-After: 5`，消息与普通请求相同（"server busy, retry later"，Gemini 错误格式）；流式响应已经开始，改不了状态码，和后续轮次上游失败时一样在流里发一个错误事件（code 503）后结束。访问日志的 err 记为 `web search follow-up: request body budget exhausted`。等待期间客户端断开则直接结束。
- **对客户端的输出**：流式时同一个 gemStream 跨轮继续输出，搜索和等待期间发保活。非流式时用 collect 模式，最后合并成一个 GenerateContentResponse。最终块带 `groundingMetadata`（`webSearchQueries` 和 `groundingChunks`），usage 是各轮之和再加上搜索模型的 token。
- **搜索本身**：用客户端自己的账号经 `sendSide` 调用 `/responses`，模型是 `COMET_SEARCH_MODEL`，带 `web_search` 工具、`store:false`；摘要取输出文本，来源取 `url_citation` 标注。
- **Codex**：`POST /v1/alpha/search` 也用同样的方式搜索，响应格式为 `{output, results[{type:text_result, ref_id, url, title}]}`。请求体上限仍是 1 MiB（不跟 `COMET_MAX_BODY`），读取方式与其它入口相同（`readBody`：池化缓冲、读取停滞超时），读取期间计入请求体预算（见 6.2）；解析出搜索要用的字段、拼好提示词后立即归还，搜索期间只占搜索请求本身的预算。读不到时：超过 1 MiB 回 413，5 秒内申请不到预算（或请求体比整个预算还大）回 503、`Retry-After: 5`，其它读取失败回 400；错误格式不变（`{"error":{"message","type":"invalid_request_error"}}`）。和其它 POST 端点一样受并发上限约束（见 6.5）：`admit` 之后拿 `s.sem` 的名额，满了立即回 503、`Retry-After: 1`，消息 `too many concurrent requests`，格式同上；运行期间计入 `stats.inflight`，结束后按状态码计入 `requests`（`alpha_search <状态码>`，`/metrics` 里是 `endpoint="alpha_search"`）。处理函数自己的日志不变，状态码由一个只记状态的 `statusWriter` 取得（它实现 `Unwrap`，读取停滞超时照常生效）。
- **实测**（gemini-3.8-flash，搜索模型 gpt-6-luna）：问最近一场 F1 大奖赛，模型搜了两次，答出了最近一站的结果。每次搜索约 6 秒、0.9 万到 1.5 万 token。用 gpt-5.4-nano 做搜索模型时答出的是旧赛季的结果，所以默认用 gpt-6-luna。流式和非流式都验证过，客户端看不到隐藏的函数调用。

### 12.4 媒体

- **处理顺序**：媒体在翻译之前预处理（`prepareMedia`），结果按 part 在请求体里的偏移交给翻译层替换。docx 在翻译时同步转换。
- **下载**（`COMET_FETCH_URLS`）：
  - 在建立连接时检查目标 IP（`net.Dialer.Control`），拒绝内网、回环、链路本地、CGNAT 和保留地址；重定向和 DNS 重绑定同样经过这道检查。不走 `HTTPS_PROXY`，因为走代理就看不到实际连接的地址。
  - 类型判断以文件内容为准：声明是图片、内容却对不上的，不当图片处理。
  - 链接的查询串不会写进日志，也不会出现在发给模型的说明里。
  - 实测：GitHub favicon（图片）和 golang/go 的 README（文本）都识别正确；`169.254.169.254` 被拦下，模型收到的是"无法下载"的说明。
- **视频**（`COMET_VIDEO_FRAMES`）：
  - 先用 ffprobe 取时长，再算帧率：`fps = min(1, 宫格张数 × 16 / 时长)`。
  - 用 ffmpeg 一次完成抽帧、缩放（宽 384）和 4x4 拼图，不在 Go 里合成图片。
  - ffmpeg 加了 `-protocol_whitelist file`；输入像播放列表、concat 脚本或纯文本的一律拒绝。
  - 最多同时跑 2 个 ffmpeg，单段视频超时 60 秒。
  - 宫格图固定为全范围 4:2:0（滤镜链末尾 `scale=…:out_range=full,tile=4x4,format=yuvj420p`），编码加 `-strict unofficial`。帧被标成有限范围时，ffmpeg 8 的 mjpeg 编码器拒绝启动（退出码 234，`Non full-range YUV is non-standard`）。两者缺一不可：只加 `-strict` 会写出有限范围的 JPEG，Go 的解码器和多数看图软件忽略范围标记，画面发灰。
  - 实测：12 秒的 testsrc 视频，模型能描述出画面里的计时器。
- **SVG**（svg.go）：上游只收位图，`data:image/svg+xml` 会被拒，所以 SVG 从不作为图片发出。
  - 文本：不超过 32 KiB、UTF-8、含 `<svg`、没有内嵌位图（`data:image/`、`base64,`、`<image`、`<feimage`、`:image`）、超过 4 KiB 时 `d`/`points` 属性合计不超过一半，就以 `[image/svg+xml]` 加源码作为文本 part。始终开启，不需要 ffmpeg。
  - 渲染（`COMET_SVG_RENDER`）：在媒体预处理里用 ffmpeg 的 librsvg 解码器渲染（`-c:v librsvg -f svg_pipe`，输入写临时文件），叠在白底上输出 PNG。两边都在渲染前定好：长边 1024，宽高比取根元素的 `viewBox`，其次是绝对单位的 `width`/`height`，短边至少 16，未知时 1024x1024，并加 `-keep_ar 0`。只给一边时 librsvg 按声明的比例算另一边，10x1000 的 SVG 会渲染成 1024x102400。
  - 资源限制：`ulimit -v`（1.2 GB）后 exec ffmpeg；实测 3000 个 `feFlood` 的 140 KB SVG 不加限制几秒内涨到数 GB，加限制后约 1 秒失败。输入最多 4 MiB，最多同时 2 个，单次 10 秒，每个请求合计 15 秒（含排队）。输出尺寸不符即视为失败。失败日志每 5 分钟最多一条。
  - 外部引用不加载：ffmpeg 把 SVG 从内存交给 librsvg，没有基准路径，`file://`、绝对或相对路径、http 都不读（测试里有对照：同一张图用 data: URL 能渲染出来）。
  - 失败或未开启时按不支持的内容处理。下载来的 SVG（内容嗅探为 `text/plain` 或 `text/xml`）走同样的判断，小的仍按文本发送。
- **docx**：只取 `word/document.xml` 的正文；解压后最多读 64 MiB，转出的文本最多 1 MiB。实测：模型能准确读出文档里的代号和预算。

### 12.5 附件转文本的通用层（attach.go）

- **两层结构**：
  - `textConverter` 只关心文件格式，提供 `accepts(mime)`（不解码的快速判断）、`match(mime, 字节)` 和 `text(字节)` 三个函数。
  - 各协议只负责找到附件块：Gemini 在翻译时处理 `inlineData`，`media.go` 处理下载来的文件，`findAttachments` 处理 chat 的 `file` part 和 messages 的 `document` block。
  - 渲染统一在 `attachmentText` 里完成：标题、截断说明，读失败时换成说明文字。
  - 以后加新格式（比如 PDF 转文本）只需要再登记一个转换器，三个入口自动生效。
- **chat 和 messages 的处理时机**：在别的改写之前替换请求体（`bb.replace`），排在 `scanRequest` 之后（6.8）：替换了就从扫描前的 `reqInfo` 对新字节再跑一遍 `scanRequest`，所以 model 等字段的 span 仍然都基于新的请求体，不会和 `stripChatParts` 的整段改写冲突。
- **门控**：请求体里没有文件块标记（`mkFile`：`"file_data"` 键，或值可能解码成 `document` 的 `"type"` 键），或者 `wordprocessingml`、`.docx"`、`application/octet-stream`、`application/zip` 一个都不含时直接跳过。文件块标记和 `.docx"` 在 `scanRequest` 的顶层扫描里顺带找；有文件块标记而没有 `.docx"` 时，另外三个词另走一遍（`attachWords`）。`findAttachments` 返回的块都有文件块标记之一，所以跳过的请求本来也转换不了任何东西（证明见 6.8）。
- **data URL**：判断 MIME 前先把开头的 `\/` 还原成 `/`，因为有的 JSON 编码器会转义斜杠。
- **转换结果缓存**（`convCache`）：附件留在对话里，之后每一轮都会再发一次同一个文件。转换器对一个文件的结果按 sha256 缓存，16 MiB，先进先出，单项超过 4 MiB 不缓存。chat 和 messages 用请求体里原样的 base64 字符串（加上写法——裸 base64 还是 data URL——和 MIME）作键，命中时连反转义和解码都省掉；Gemini 和下载来的文件用解码后的字节作键，同一个文件以不同写法到来时各占一项。只缓存由文件字节决定的失败（`docxStableErr`）。计数和失败日志仍是每个请求一次，转出的文字逐字节相同。命中时 `BenchmarkConvertAttachmentsRepeatedDocx` 0.17–0.24 ms / 616 KB / 18 allocs（不缓存时 16 ms / 5.56 MB / 92,160 allocs），`BenchmarkAttachmentTextRepeatedDocx` 0.05 ms（不缓存时 15.6 ms）。
- **实测**：gpt-4.1 走 chat 的 `file` part、claude-haiku-4.5 走 messages 的 `document`，都正确读出了内容。关掉转换时，Copilot 对 messages 入口的 docx 返回 400 `media_type must be application/pdf`。

### 12.6 图片（images.go）

Copilot 实测的限制：

| 情况 | 结果 |
|---|---|
| `/chat/completions` 请求体 5,240,106 字节 | 200 |
| `/chat/completions` 请求体 5,250,106 字节 | 413 Request Entity Too Large（上限就是 5 MiB） |
| `/v1/messages`、`/responses` 请求体 16 MB | 200（再大就超过 comet 自己的 `COMET_MAX_BODY`） |
| Claude 单图 base64 超过 10 MiB | 400 `image exceeds 10 MB maximum` |
| Claude 图片一边超过 8000 px | 400，messages 和 chat 入口都一样；GPT、Gemini 接受 |
| 截断的 PNG | 所有入口 400：`Could not process image`、`could not parse image`、`invalid request body`、`Bad Request` |

- **找图**：只在 `messages` 和 `input` 里递归找，所以工具结果里的截图也算；system 不碰。识别三种块：chat 的 `image_url`（data URL）、messages 的 `image`（base64 source）、responses 的 `input_image`。按出现顺序就是从旧到新。找图是一遍解析（`imgWalk`）：每个值只解析一次，对象的成员读一遍，同时得到「是不是图片块」和 `imageBlock` 要的成员。遇到格式错误或含 `"`、`{`、`[` 的标量时退回逐层遍历（`walkImages`），所以结果与它相同。
- **触发条件**：请求体超过所走上游的上限（目前只有 chat 有，Gemini 翻译后也算 chat）；或者单张图超过 Claude 的硬限制。查尺寸时，PNG 和 GIF 在前 4096 个字符全是 base64 字母时只解开头 32 个字符（`sideHeader`，零分配），结果与解码开头 4 KB 逐字节相同。JPEG 在用到的字符全是字母时也不先解码窗口（`sideJPEG`）：`image.DecodeConfig` 通过 `b64Reader` 读，解码器要多少字节就解多少，每次 1024 个字符，读到帧头（JFIF）或扫描开始就停；`b64Reader` 有 `Peek`，`image.DecodeConfig` 不用再套 `bufio`。整窗解码的做法是把 256 KB 窗口整个解码，窗口里有一个解不开的字符就得 0，所以读过前 4 KB 的还要确认窗口其余部分全是字母（`b64Plain` 一次看 16 个字节），这样结果与整窗解码逐字节相同，论证在 `sideJPEG` 的注释里。其余情况（转义的斜杠、填充、其他字符、其他格式）解码 base64 开头 4 KB，JPEG 读不出来再扩到 256 KB（`sideDecode`）。50 张截图的请求检查一遍 0.29 ms / 19 KB / 160 allocs（`BenchmarkFitImagesMessages50`）；30 张照片（每张约 340 KB，帧头前有 30 KB 的 EXIF）6.6–9.2 ms / 442 KB / 159 allocs（`BenchmarkFitImagesMessagesJPEG30`，测时机器负载高），其中的分配大多是 `image/jpeg` 自己的解码器状态，每张 13.5 KB。不带图的请求不多扫描：图片标记来自请求的那一遍标记扫描（6.8）。
- **缩图**：DecodeConfig 先查像素数（上限 5000 万，防解码炸弹），铺白底，按面积平均缩小，JPEG 质量 85。结果按 sha256 缓存（64 MiB），同一张图每轮得到同样的字节。全局最多 2 个请求同时解码（`imgSem`），每个请求 3 个 worker。`imgSem` 在第一张两级缓存（本进程、实例间共享）都没命中、要真正解码的图片处才占用（`imgSlot`），一直占到请求结束；不需要处理或全部命中缓存的请求不排在正在缩大图的请求后面。等待 `imgSem` 时请求的 context 结束，整个请求不做任何改动，缩图和裁图的计数在最后才加，所以放弃等待的请求不计数。
- **写回**：`fitImagesIf` 只返回改写，由调用方用 `bodyBuf.apply` 不补空格地写回（5.3 的压实）：裁掉或缩小的图让请求体变短，通常在原缓冲里完成，发往上游的字节与拷贝的相同。只有 messages 的 `media_type` 换成 `"image/jpeg"`（多 1 字节）这类增长在第一处删减之前超过空位时才拷贝。Gemini 入口翻译后的请求体前面没有空位，同样先试压实，`msgsEnd` 随前面的改写移动。
- **裁图**：算出需要裁几张，再向上取整到 5 的倍数，从最早的开始换成对应协议的文字块（responses 用 `input_text`）。
- **清洗**：只在 dispatch 收到 400、请求体里有图片时做一次。解不开的换成文字说明，JPEG 去掉 APP2 `ICC_PROFILE` 段。什么都没改就原样返回 400，不重试。
- **实测**：8.7 MB 的大图在 chat（gpt-4.1、claude-haiku-4.5）、messages、Gemini 入口不处理时分别是 413 或 400，开启后都是 200；9000 px 宽的图在 messages 和 Claude 的 chat 上不处理时是 400，开启后是 200；截断的 PNG 在四个入口都是清洗后重发成功。

### 12.7 提前提交、工具结果里的图片、schema 规则对齐

- **提前提交（earlycommit.go）**：
  - 实测 Copilot 在推理阶段会压着响应头：gpt-5.4-nano 开高推理 30.3 秒才回头，gpt-6-luna 10.6 秒，claude-haiku-4.5 开 thinking 0.4 秒，Gemini 2–3 秒。
  - dispatch 给 ResponseWriter 套一层 `commitWriter`。只在某次 attempt 等响应头期间，定时器才会写（`wait(true/false)` 在锁内切换），所以和处理函数的写入不会交错。
  - 提交后，之后的 200 响应头被吞掉，响应体原样透传；错误响应缓存起来，在 `finish` 里转成流内错误。`finish` 在锁内置 `closed`，之后定时器不再写，与 `relay` 返回后保活定时器不再写（5.6）是同一种保护。
  - Gemini 数组流在 `[` 之前发换行做保活，这在 JSON 里是合法的空白。
  - 上游回头之后，`relay` 的第一个保活从 `commitWriter` 最后一次写（`sentAt`）起算，不从流自己的响应头起算：提交之后那些响应头被吞掉了（5.6）。
  - 提交之后，chat、Responses、messages 的流没有以协议的最后一个事件结束时（上游什么都没发也算），同样在流里补该协议的错误事件，与这里的错误同一个写法（5.8）。没提交时上游什么都没发就结束，回的是真正的 HTTP 错误。没提交时这几种流的响应头等上游的第一批字节，最多等到提前提交的时间（5.6），客户端收到第一个字节的时间不比提前提交晚。
  - 等响应头的超时（`COMET_HEADER_TIMEOUT`）是 10 分钟。Gemini 思考模型在 Copilot 负载高时，偶尔 5 分钟还不回响应头（5 分钟的上限下，下游代理一天里收到约 50 次 `upstream header timeout`）。再长意义不大：Copilot 对单个请求约 630 秒就从它那边断开（`CANCEL`），不管首字来得早晚，10 分钟时才回头的请求只剩半分钟输出。提前提交之后 comet 每 20 秒发一次保活，前面的代理和客户端不会因为等得久而断开；前面的代理自己等响应头的上限要比这个值长，否则会先于 comet 超时。
- **工具结果里的 data URL（gemini_req.go `extractDataURLImages`）**：在已经 JSON 转义过的工具结果文本里找 `data:image/…;base64,`，转义一层或两层都能识别（`\/`、`\\/`）。图片挪进紧随其后的 user 消息，和 `functionResponse.parts` 里的图片走同一条路径。只挪真的图片：解码后至少 256 字节，且开头确实是图片文件头（PNG 还要读得出宽高；HEIC / AVIF 按 `ftyp` 识别），只解开头 1 KiB。工具结果也可能是模型读到的源码，里面的 `"data:image/png;base64,iVBORw0KGgo="`（只有 PNG 签名）或 1x1 GIF 字面量原样留作文字：把这种字面量挪成图片，模型看到的源码就被改了，上游还会报图片无效。
- **缺 MIME 的 inlineData**：`mimeType` 为空或是 `application/octet-stream` 时，解码开头 72 字节嗅探类型，是图片就照常发，不当成不支持的内容丢掉。
- **schema 规则**：与一套实测过的规则表逐条对齐（结构类规则最初取自 yetone/magpie，MIT 许可），其中包括：
  - enum 补 type 覆盖 anyOf/oneOf 之下的任意深度，判断类型时忽略 null；
  - 数组上的 enum 挪进 items，没有 items 就新建一个；
  - type 写成列表、items 为空时补带类型的 items；
  - 合并 anyOf 后补 `type: object`；
  - 元组补 `type: array`。

### 12.8 诊断：结束原因与失败请求抽样

- **访问日志补字段**：`finish`（结束原因）、`max_out`（请求设定的输出上限）、`cached_tok`、`reason_tok`。`finish` 加 `max_out` 用来判断回答是否写满上限被截断；`truncated_outputs` 计数器统计这类请求。
  - 不改转发热路径，仍然只看已有的 2 KiB 尾窗口（`readTail`）。实测 Copilot 输出的 JSON 键按字母序排列，所以 Responses 的事件 `type`（`response.incomplete`）、顶层 `status` 和 `usage` 都在末尾，回答再长也在窗口里。chat 取最后一个非 null 的 `finish_reason`，messages 取 `stop_reason`。
  - `max_out` 来自请求的 `max_tokens`、`max_completion_tokens` 或 `max_output_tokens`，在 `scanRequest` 那一遍顶层扫描里顺带读出；Gemini 用翻译器写进译文的值（`gemResult.maxOut`，见 11.5），不扫描译文。
  - Responses 的 `incomplete` 也可能是内容过滤导致的，原因字段 `incomplete_details` 在对象开头、窗口之外，所以计数器把它一并算作截断。
  - 不另做按模型的首字时间分布：`ttfb_ms` 是上游响应头的真实时间，不受提前提交影响，从日志统计即可。
- **失败请求抽样（capture.go，`COMET_CAPTURE_DIR`，默认关）**：
  - 触发：上游 4xx 且属于请求本身的问题，也就是 dispatch 里「请求本身有错」的那个分支。401/402/403/429 是账号问题，不抽样。
  - 分桶：上游模型 + 状态码 + 错误信息（数字串换成 `#`），每桶每小时 `COMET_CAPTURE_PER_HOUR` 份。目录按 `COMET_CAPTURE_MAX_FILES` 和 `COMET_CAPTURE_MAX_SIZE` 封顶，文件名以 UTC 时间开头，按名字排序删最旧的。
  - 内存：不复制请求体，`bodyBuf.retain()` 多持有一份引用，写完再释放，预算照常计入。队列只有 4 个槽位，满了丢弃并计入 `captures_dropped`。
  - 文件格式：一个 JSON 对象，元数据加上游原始错误体（字符串）加 `body`（原样嵌入；不是合法 JSON 时存成字符串）。先写临时文件再 rename，权限 0600，目录 0700。不保存请求头和查询串。
  - 默认关的理由：文件里是完整的提示词。相对路径按 `$STATE_DIRECTORY` 解析，配合单元里的 `StateDirectory=` 使用。
  - 不另记 413 的体积构成：缩图和裁旧图已经处理了绝大多数超限，剩下的情况用抽样就能看到完整请求体。

### 12.9 日志轮转

`COMET_LOG_FILE` 指定日志文件后，写入前检查大小，超过 `COMET_LOG_MAX_SIZE` 就轮转（`.1` 改名为 `.2`，依此类推），只保留 `COMET_LOG_MAX_FILES` 份。`SIGHUP` 会重新打开文件，方便配合外部 logrotate。

### 12.10 流续写（streamcont.go、gemini_cont.go）

`COMET_STREAM_CONTINUE`，默认关。Copilot 会在请求开始后约 10 分 31 秒用 `RST_STREAM CANCEL` 掐掉长的 Gemini 流（没有文档；也有更长的流没事，所以不写死时间），连接偶尔也会在流中间丢。这时客户端已经收了很多正文，重发会重复，连接重发（`mayResend`）只管还没有响应头的时候。

- **做法**：把译文的 chat 请求再发一次，`messages` 末尾加一条 `{"role":"assistant","content":已发出的正文}`（prefill），续写经同一个 gemStream 接进客户端的流。实测（2026-12-15）Copilot 的 gemini-4-carbon、gemini-4-neon、gemini-4-hydrogen 都从这一轮接着写；续写开头从不带空白，prefill 末尾的空白被忽略。
- **分层**：streamcont.go 与协议无关：已发出的文字、接缝（`seamCut`、`seamJoin`、`seamSep`、`seamRestarted`）、token 估算、用量改写、续写请求体（`chatContinueBody`：追加 assistant 消息，`max_tokens`/`max_completion_tokens` 减去已发出内容的偏低估算，不低于 min(原值, 1024)）。gemini_cont.go 是 gemStream 上的钩子和 `continueGemini` 循环。chat、messages 以后可以复用，现在不开：没有证据表明 Copilot 掐它们，也没验证过 prefill。
- **断流**：gemStream 打开状态下的读错误、没有结束信号的 EOF、服务端一类的流内错误对象（code ≥ 500 或 server_error 等），在关着功能时直接 `fail`；开着时调 `broke`，能续写就进 `gsBreak`（不写错误，丢掉没完整的调用、这一段的 finish 和 usage），`serveGemini` 看到 `gsBreak` 交给 `continueGemini`。空闲超时不续写，只有已发出完整调用时按正常结束收尾。
- **不续写**（`refuse`，按顺序）：deny（模型不在名单、请求体超过 `COMET_STREAM_CONTINUE_MAX_BODY`（默认 2 MiB）、chat 体有非 text 的 `response_format`、留着的续写请求体合计会超过 `COMET_STREAM_CONTINUE_BUDGET`（默认 `COMET_BODY_BUDGET` 的 1/4，`budget`）、正文解不开）；客户端走了；已发出完整调用 → `fn_call_end`：补 STOP 结束块，上游没报用量时用偏低估算（`estimateTokensLow` 的 prompt + 已发正文和调用参数）；没有非空白正文；已续写 2 次；超过 `COMET_STREAM_CONTINUE_MAX_AGE`。排空期间（`s.draining`）不发新的续写。续写没有添任何可见正文或调用就结束（`empty`）不算结束，发原来的错误。搜索请求、非流式客户端根本不建续写状态。deny 的请求和关着时输出逐字节相同（`TestStreamContinueOffUnchanged`）。
- **请求体**：能续写的请求，`dispatch` 不在 2xx 时放掉 bodyBuf，而交给 `serveGemini` 留到流结束（与 12.3 搜索相同，计入预算）。续写请求体先按上限申请预算再拷贝（同 `nextRoundBody`），发不出去时隔 1 秒再试（算一次续写），经 `sendSide` 发：401 重换 token、连接断了重发一次。`X-Initiator` 设为 `agent`。等响应头期间 `withPings` 保活。
- **接缝**：prefill 停在最后一个空白之前（或中日文字符之间、退最多 3 个字），之后已发出的 overlap 要由续写重写出来，不看空白比较，对上就丢掉 overlap 只转发新的；对不上时这次续写一个字都没转发，`stopUp` 取消它，整段正文当 prefill 再发一次（同一次续写，不计数），分隔靠猜。续写开头 24 个非空白字符与正文开头相同即判为从头重答，放弃并发原来的错误。续写等待对上期间文字扣着；遇到完整调用、finish、`[DONE]`、EOF 时按 final 判定。续写的 reasoning_text 不转发，`reasoning_opaque` 照常由 gemStream 挂到结束块或第一个调用上。responseId / modelVersion 本来就只取第一条流的。
- **流内错误对象**断流时 `stopUp` 取消还开着的上游响应；每次续写 relay 前清掉上一次空闲计时留下的 `st.idle`。
- **用量**：续写报的用量原样存着，到正常结束（`contFinish`）或 `fn_call_end` 时才改写，这时接缝已定、overlap 已扣。偏低估算：ASCII 6 字节一个 token（一段空白算一个字节），其它字母文字 5 个字符，韩文 3 个，中日文 2 个。见 streamcont.go 文件头：prompt 减 prefill 的偏高估算，cached 不超过新 prompt、不跟着减，candidates = 已发正文的偏低估算（再取续写「字节/token」比例算出的更小值）+ 续写的 candidates − 被丢掉的 overlap 的偏高估算，thoughts 照收，total 随之调整。
- **观测**：访问日志 `cont=`（事件，逗号分隔，最多 8 个），`/stats` 的 `stream_continue`、`/metrics` 的 `comet_stream_continue_total{endpoint,event}`；每个续写请求一行 `stream continuation` 事件日志（n、cause、mode、prefill/overlap 字节数、等待时间）。
