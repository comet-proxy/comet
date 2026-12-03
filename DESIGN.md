# comet 架构设计文档

> comet：一个只做 GitHub Copilot 反向代理的 Go 程序。零运行时依赖的单静态二进制、流式透传、低内存。
> 本文是实现依据：给出文件布局、关键类型与函数签名、数据流、配置面，不含实现代码。
> 标注「待实测」的条目是参考项目里没有直接证据的地方，实现对应阶段前要用真实账号验证一次。

---

## 0. 设计依据

结论来自两个参考项目和线上运行事实，下文每个决定都可追溯到这里。

| 事实 | 来源 |
|---|---|
| Copilot 在同一个 API 主机上原生提供三种协议：`/chat/completions`、`/responses`、`/v1/messages`；主机地址不带 `/v1` | Astra-Gate `catalog.json` 的 `github-copilot-subscription` 模板、`SubscriptionOAuth.cs` 注释 |
| `/models` 的每一行带 `supported_endpoints`，取值有 `/chat/completions`、`/responses`、`ws:/responses`、`/v1/messages` | Astra-Gate `ProviderProbe.SupportedProtocols` |
| 模型按协议分家：GPT 系只走 Responses，Claude 系走 Messages；把 Claude 发到 `/responses` 会得到 `model_not_supported` | Astra-Gate `GatewayRouter.SelectEndpoint`、`PromptCacheKeys.cs` |
| Copilot 的 Claude 模型名是点号版本（`claude-haiku-4.5`），Anthropic 客户端发的是横线版本加日期后缀，Claude Code 还会加 `[1m]` | Astra-Gate `CopilotModelIds.cs` |
| 设备码登录：client id `Iv1.b507a08c87ecfe98`，scope 改用最小权限 `read:user`（Astra-Gate 用的是 `repo workflow`），端点 `github.com/login/device/code` 与 `github.com/login/oauth/access_token` | Astra-Gate `SubscriptionOAuth.cs` |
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
1. 把一组 GitHub 账号的 Copilot 订阅以 OpenAI / Anthropic 兼容接口暴露出来。
2. 产物零运行时依赖：`CGO_ENABLED=0` 出单个静态二进制，不链接 libc，也不加载动态库。可以引入纯 Go 的第三方模块，但要确实值得；目前只用标准库。
3. 1 vCPU / 512MB 的 VPS 上稳定承载 200 条并发流，常驻内存小于 60MB（不含在途请求体）。
4. 一个 token 就能跑；其余全部有默认值。
5. 多账号号池：会话粘性、按状态码冷却、失败换号、token 文件热加载。

### 非目标
- 不接任何其它上游，不做多 provider 抽象。
- 不做通用协议互转。唯一例外见 2.3，且放在最后一个阶段。
- 不做管理界面、数据库、计费、用户体系、按 key 限流。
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
| `GET /v1/models` | `/models` | 返回缓存的合并目录 |
| `GET /healthz` | 无 | 免鉴权 |
| `GET /stats`、`GET /metrics` | 无 | 需鉴权 |

每个路径同时接受不带 `/v1` 前缀的写法（`/chat/completions` 等），因为不少客户端的 base URL 填法不统一，兼容它只是多几条路由。

### 2.2 协议与模型不匹配时

模型目录记录每个模型的 `supported_endpoints`。客户端用了模型不支持的协议时，comet 直接回 400，并在消息里写明该模型支持哪些端点。例如：`model "gpt-x" is only served via /v1/responses on Copilot`。

理由：不透明地翻译会让客户端拿到形状正确但语义有损的结果；明确的 400 让用户改一行配置就能走原生路径。

### 2.3 唯一的翻译层：chat 到 responses 的桥（阶段 4，默认关闭）

GPT 系模型在 Copilot 上只走 Responses，而只会说 chat 的客户端最多，所以这是唯一值得做的翻译方向。其它方向（messages 与 chat 互转、responses 转 messages）不做。

- 开关：`COMET_CHAT_BRIDGE=1`。
- 代价：
  - 请求体必须完整解码再编码，没有字节级捷径。
  - 响应流要逐事件转码，不再零拷贝，每条流多一个约 4KB 的状态机。
  - reasoning、内置工具等字段有损。
- 实现约束：单独放在 `bridge.go`，对主流水线只暴露两个函数，关掉时零开销。
- 桥接请求若客户端没给 `prompt_cache_key`，一并注入（见 5.3）。

### 2.4 客户端鉴权

- 静态 key，来自 `COMET_API_KEYS`（逗号分隔）或 `COMET_API_KEYS_FILE`（每行一个，热加载）。
- 接受三种写法：`Authorization: Bearer <key>`、`x-api-key: <key>`、`api-key: <key>`。Anthropic 客户端用第二种。
- 没有配置任何 key 时：监听地址是回环地址则放行；否则拒绝启动，除非显式设置 `COMET_NO_AUTH=1`。这样默认不会在公网裸奔。
- 客户端的凭据头永远不转发给上游。

### 2.5 comet 自己产生的错误

按入口协议选形状，状态码照常：
- OpenAI 端点：`{"error":{"message":"...","type":"...","code":"..."}}`
- Anthropic 端点：`{"type":"error","error":{"type":"...","message":"..."}}`

上游返回的错误体原样转发，不改写。

---

## 3. 上游鉴权

### 3.1 凭据类型

按前缀自动识别，用户不用声明类型。

| 前缀 | 类型 | 用法 |
|---|---|---|
| `gho_`、`ghu_` | OAuth | 用它调 `copilot_internal/v2/token` 换短时 Copilot token，拿 `token` 与 `endpoints.api` |
| `github_pat_` | 细粒度 PAT | 不换 token。调 `copilot_internal/user` 确认订阅并取 `endpoints.api`，之后 PAT 本身当 Bearer |
| 其它 | 无效 | 加载时记一条日志并跳过 |

### 3.2 类型与签名（`account.go`）

```go
type credKind uint8
const ( credOAuth credKind = iota; credPAT )

type account struct {
    id    string   // sha256(token) 前 8 位十六进制，日志和 /stats 只出现它
    label string   // tokens 文件里的可选标签
    kind  credKind
    gh    string   // GitHub token，永不写日志

    exch sync.Mutex                    // 换 token 的单飞锁
    cred atomic.Pointer[upstreamCred]  // 热路径无锁读取
    // 冷却与统计字段见 4.3
}

type upstreamCred struct {
    bearer    string    // Copilot 短时 token，或 PAT 本身
    apiBase   string    // 该账号的 endpoints.api，已去尾斜杠并通过主机校验
    refreshAt time.Time
}

// 返回可用凭据；过期或缺失时在 exch 锁内换新。force 用于上游 401 之后。
func (a *account) credential(ctx context.Context, c *githubClient, force bool) (*upstreamCred, error)

type githubClient struct {
    hc       *http.Client
    apiBase  string // 默认 https://api.github.com，测试时指向 httptest
    webBase  string // 默认 https://github.com，设备码流程用
}
func (c *githubClient) exchangeToken(ctx context.Context, gh string) (tokenResp, error) // v2/token
func (c *githubClient) userInfo(ctx context.Context, gh string) (userResp, error)       // copilot_internal/user

var errCredRejected = errors.New("github credential rejected") // 401/403/404
```

### 3.3 刷新时机

- OAuth：`refreshAt = min(now + refresh_in, expires_at - 5min)`；两个字段都缺失时按 25 分钟。
- PAT：每小时重新调一次 `userInfo`，顺带更新额度快照。
- 懒刷新是主路径：请求到来时发现过期就在单飞锁内换。
- 主动刷新是补充：一个全局 goroutine 每 30 秒扫一遍，只给最近 30 分钟用过且 2 分钟内到期的账号提前换。闲置账号不唤醒，避免无意义的 GitHub 请求。
- 换 token 的请求超时 20 秒，响应体最多读 64KB。先看状态码再解析 JSON，因为错误体可能是纯文本。

### 3.4 `endpoints.api` 的使用与校验

- 每个账号用自己拿到的 `endpoints.api`（个人、Business、Enterprise 的主机不同）。缺失时退回 `https://api.githubcopilot.com`。
- 校验：必须是 `https`，主机必须是 `githubcopilot.com` 或其子域，或 `*.ghe.com`。不通过就用默认值并记日志。这是为了防止一个异常响应把 Bearer 发到任意主机。
- `COMET_API_BASE` 可整体覆盖（测试用），覆盖值不做主机校验。

### 3.5 `comet login`（阶段 3）

内置设备码登录，因为它只有两个表单请求，却免去了用户自己去别处找 token。

1. `POST {web}/login/device/code`，表单 `client_id=Iv1.b507a08c87ecfe98&scope=read:user`，`Accept: application/json`。
2. 终端打印 `verification_uri` 和 `user_code`。
3. 按返回的 `interval` 轮询 `POST {web}/login/oauth/access_token`，`grant_type=urn:ietf:params:oauth:grant-type:device_code`。处理 `authorization_pending`、`slow_down`（间隔加 5 秒）、`expired_token`、`access_denied`。
4. 拿到 token 后立即试换一次 Copilot token。成功才写入；失败则提示该账号没有 Copilot 订阅。
5. 追加写入 tokens 文件（权限 0600，目录 0700），正在运行的服务通过热加载自动接入。

同阶段提供 `comet check`：逐个校验 tokens 文件里的账号，打印短 id、套餐、额度剩余、重置日期，不打印 token。

---

## 4. 账号池

### 4.1 tokens 文件

```
# 每行一个 token，后面可跟一个标签；# 开始注释
gho_xxxxxxxxxxxxxxxx  alice
github_pat_xxxxxxxx   bob-pat
```

- 来源优先级：`-tokens` 标志，`COMET_TOKENS_FILE`，`COMET_TOKEN`（逗号分隔，免文件），最后是默认路径 `$XDG_CONFIG_HOME/comet/tokens`（即 `~/.config/comet/tokens`）。
- 热加载：每 5 秒 `os.Stat` 一次，mtime 或大小变了才重读；另外响应 `SIGHUP`。用轮询是因为标准库没有 fsnotify，而一次 stat 的成本可以忽略。
- 替换规则：整体替换账号列表，仍在文件里的 token 沿用原对象，保留已换的凭据、冷却和统计。读文件失败时保留现有账号。

### 4.2 选择策略（`pool.go`）

```go
type pool struct {
    accounts atomic.Pointer[[]*account] // 热加载时整体替换
    rr       atomic.Uint64
    now      func() time.Time           // 测试注入假时钟
}

// 返回本次请求要依次尝试的账号，最多 maxTries 个，已跳过冷却中和不提供该模型的账号。
func (p *pool) pick(sess uint64, model string, maxTries int) []*account
```

- 有会话键时用 rendezvous hashing：对每个账号算 `mix(sess, account.idHash)`，按得分降序。选它而不是取模，是因为账号增删或冷却时只有落在该账号上的会话会移动，冷却结束后会话自动回到原账号。
- 没有会话键时：在可用账号里选在途请求数最少的，平局按轮询。
- 账号数通常是个位数到几十个，每次请求线性扫描即可，不建索引。

### 4.3 会话粘性

粘性是必要的：上游的提示词缓存按账号隔离，同一会话换号就是冷缓存。

会话键的来源，按顺序取第一个有的：
1. 客户端头 `X-Session-Id`。
2. 请求体顶层的 `prompt_cache_key`（Responses）或 `metadata.user_id`（Messages）。
3. 兜底：`fnv64(model + system 或 instructions 的前 2KB 原始字节 + messages 或 input 第一个元素的前 4KB 原始字节)`。

第 3 项直接哈希原始字节，不解码。只取第一个元素是因为它在整段对话中不变，而数组的后续部分每轮都在增长。

### 4.4 冷却

冷却分两个作用域：整个账号，或账号上的某个模型。402 与 403 用模型作用域，因为高级额度用完后不计费的模型仍然可用，把整个账号停掉是浪费。

| 触发 | 作用域 | 时长 | 后续动作 |
|---|---|---|---|
| 换 token 或 `userInfo` 回 401/403/404 | 账号 | 30 分钟 | 换号 |
| 换 token 网络错误或 5xx | 账号 | 15 秒 | 换号 |
| 推理 401，OAuth 账号 | 无 | 无 | 丢弃缓存的 Copilot token，同账号强制重换后重试一次；再 401 则账号冷却 30 分钟并换号 |
| 推理 401，PAT 账号 | 账号 | 30 分钟 | 换号 |
| 推理 401 且响应体含 `does not belong to this connection` | 无 | 无 | 不是凭据问题，见 5.4 |
| 402 | 账号加模型 | 到 `quota_reset_date`，未知时 6 小时，上限 24 小时 | 换号 |
| 403 | 账号加模型 | 30 分钟 | 换号 |
| 400 且错误码是 `model_not_supported` | 账号加模型 | 30 分钟 | 换号 |
| 429 | 账号 | `Retry-After`，夹在 5 秒到 1 小时之间；没有则 60 秒 | 换号 |
| 5xx、连接错误、首字节超时 | 账号 | 15 秒 | 换号 |
| 其它 4xx（400、404、413、422 等） | 无 | 无 | 请求本身的问题，原样返回客户端，不重试 |
| 客户端取消 | 无 | 无 | 不计失败 |

实现：

```go
type account struct {
    // ...
    coolUntil  atomic.Int64      // 账号级，unix 纳秒，热路径无锁
    mu         sync.Mutex        // 保护以下字段
    coolReason string
    modelCool  map[string]int64  // 模型级，过期项在读取时惰性删除
    quota      quotaSnapshot     // 最近一次 userInfo 的结果
    inflight   atomic.Int32
    ok, failed atomic.Uint64
}
func (a *account) cool(now time.Time, d time.Duration, reason, model string) // model 为空表示账号级
func (a *account) available(now time.Time, model string) bool
```

冷却只延长不缩短（取较晚的到期时间）。收到 402 后异步调一次 `userInfo` 取 `quota_reset_date` 来修正到期时间。

### 4.5 模型目录与按账号的模型可用性（`models.go`）

- 每个账号首次有可用凭据时拉一次 `GET {api}/models`（带 `OpenAI-Intent: model-access`），之后每 10 分钟刷新；失败则 1 分钟后重试，并继续使用旧目录。
- 这里用 `encoding/json` 完整解码：它不在热路径上，响应也小。
- 每个账号保存 `map[modelID]modelInfo`，`modelInfo` 含端点位掩码（chat、responses、messages）和原始 JSON 行。
- `pick` 跳过目录里没有该模型的账号。目录还没拉到的账号视为全部支持，交给上游判断。
- `/v1/models` 的响应体在目录刷新时预先渲染成一个 `[]byte`（所有账号的并集，按 id 去重），放进 `atomic.Pointer`，请求时直接写出。
- 所有账号的目录都还没拉到时，`/v1/models` 同步等待第一个账号的目录，最多 10 秒。

---

## 5. 请求流水线

### 5.1 总览（`proxy.go`）

```
客户端请求
  1. 路由、方法检查、鉴权（常数时间）
  2. 并发与请求体预算检查；把请求体读进池化缓冲
  3. scanRequest：一遍顶层扫描，得到 model、stream、会话键、initiator、vision 和待改写的片段
  4. 模型名解析；按端点位掩码校验协议
  5. applyEdits：有改写才生成新缓冲，否则直接用原字节
  6. pool.pick 得到候选账号
  7. 逐个账号尝试：取凭据，构造请求头，发往上游，等响应头
       2xx：进入第 8 步
       可重试的失败：按 4.4 冷却，换下一个
       不可重试的失败：原样返回
  8. 写响应头，流式拷贝响应体（SSE 带保活和空闲超时）
  9. 写一行访问日志，更新计数
```

```go
type endpoint uint8
const ( epChat endpoint = iota; epResponses; epMessages; epEmbeddings )

type reqInfo struct {
    ep        endpoint
    model     string   // 客户端发来的模型名
    upModel   string   // 发给上游的模型名
    stream    bool
    initiator string   // "user" 或 "agent"
    vision    bool
    sess      uint64
    edits     []spanEdit
}

func (s *server) handleGenerate(w http.ResponseWriter, r *http.Request, ep endpoint)
func (s *server) attempt(ctx context.Context, a *account, ri *reqInfo, body *bodyBuf, in http.Header) (*http.Response, attemptResult)
```

### 5.2 上游请求头（`headers.go`）

所有账号统一用 Copilot CLI 身份，因为它对 OAuth 和 PAT 两种凭据都有效，只需要一条代码路径。

| 头 | 值 |
|---|---|
| `Authorization` | `Bearer <账号凭据>` |
| `Copilot-Integration-Id` | `copilot-developer-cli` |
| `User-Agent` | `copilot/1.0.75 (client/github/cli linux v24.16.0) term/unknown` |
| `X-GitHub-Api-Version` | `2026-07-01` |
| `X-Request-Id` | 客户端发了就沿用，否则新生成 UUIDv4 |
| `X-Interaction-Id`、`X-Agent-Task-Id` | 客户端发了就沿用，否则等于 `X-Request-Id` |
| `OpenAI-Intent`、`X-Interaction-Type` | 客户端发了就沿用，否则 `conversation-agent` |
| `X-Initiator` | 客户端发了就沿用，否则按 5.3 计算 |
| `Copilot-Vision-Request` | 客户端发了就沿用；否则请求体含图片时为 `true` |
| `Content-Type` | `application/json` |
| `Accept` | 沿用客户端的 |
| `Accept-Encoding` | 固定 `identity`，原因见 6.4 |
| `anthropic-version`、`anthropic-beta` | 仅 `/v1/messages`，沿用客户端的（待实测：Copilot 是否拒绝未知的 beta 值） |

换 token 与 `userInfo` 请求用 VS Code 身份：`User-Agent: GitHubCopilotChat/0.31.2`、`Editor-Version: vscode/1.104.1`、`Editor-Plugin-Version: copilot-chat/0.31.2`、`X-GitHub-Api-Version: 2025-05-01`。

其它客户端头一律不转发，采用白名单而不是黑名单。版本字符串集中定义为常量，并各有一个环境变量可覆盖，因为它们会过时。

### 5.3 请求体处理（`body.go`、`jsonscan.go`）

原则：请求体只读入内存一次，不做 `json.Unmarshal`，改写用字节片段拼接。

```go
type span struct{ start, end int }
type spanEdit struct{ span; rep []byte }

// 一遍扫描顶层对象，返回所关心的键的值片段。不分配，不解码字符串内容。
func scanTop(buf []byte, keys ...string) (found [8]span, mask uint8, ok bool)

func skipWS(b []byte, i int) int
func skipString(b []byte, i int) (int, bool)  // 用 bytes.IndexByte 找引号，大段 base64 很快
func skipValue(b []byte, i int) (int, bool)

func scanRequest(ep endpoint, buf []byte, ri *reqInfo) error
func applyEdits(buf []byte, edits []spanEdit, dst *bodyBuf) []byte // edits 为空时返回 buf 本身
```

`scanRequest` 做的事，以及每一项的成本：

| 项目 | 适用端点 | 做法 | 成本 |
|---|---|---|---|
| 读 `model`、`stream` | 全部 | 顶层扫描 | 一遍 O(n) |
| 模型名改写 | 全部 | 名字有变化才生成一条 edit | 一次拼接 |
| 会话键 | 生成类 | 见 4.3 | 哈希最多 6KB |
| `X-Initiator` | 生成类 | 见下 | 遍历消息数组的元素边界 |
| vision 标记 | 生成类 | `bytes.Contains` 找 `"image_url"`、`"input_image"`、`"type":"image"` | 一遍 memchr |
| `stop` 字符串改成列表 | chat | 顶层 `stop` 的值以引号开头时包一层方括号 | 一条 edit |
| 去掉无 `tools` 时的 `tool_choice` | chat | 顶层有 `tool_choice` 而没有 `tools` 时删除该键 | 一条 edit |
| 剔除不支持的内容块 | chat | 见下 | 仅在预筛命中时才深入遍历 |
| 注入 `prompt_cache_key` | responses | 客户端没给时在对象开头插入 `"prompt_cache_key":"comet-<会话键十六进制>",` | 一条 edit |

**`X-Initiator` 的判定**（客户端没发该头时）：
- chat：`messages` 最后一个元素的 `role` 不是 `user` 则为 `agent`。
- responses：`input` 是字符串则为 `user`；是数组时，最后一个元素是 `role` 为 `user` 的消息则为 `user`，否则（如 `function_call_output`）为 `agent`。
- messages：最后一个元素是 `user` 且其内容里含 `"type":"tool_result"` 则为 `agent`；最后一个元素不是 `user` 也为 `agent`；其余为 `user`。
- 不提供「强制 agent」的开关，因为那是在规避计费。

**剔除不支持的内容块**（chat 只收 `text` 和 `image_url`）：
- 预筛：`bytes.Contains` 查 `"input_audio"`、`"audio_url"`、`"video_url"`、`"type":"file"`。绝大多数请求不命中，零额外成本。
- 命中才遍历 `messages[].content[]`，删除类型不是 `text` 或 `image_url` 的块；某条消息的内容因此变空时，放一个文本块 `[unsupported content omitted]`。
- `COMET_STRIP_PARTS=0` 可关闭，关闭后由上游返回 400。

**模型名解析**（`modelid.go`）：

```go
// 顺序：用户别名表，然后 Claude 名规范化。不用 regexp，手写解析。
func (m *modelMap) resolve(client string) string
// claude-haiku-4-5-20251001 -> claude-haiku-4.5；claude-3-5-sonnet -> claude-3.5-sonnet；
// claude-sonnet-4-20250514 -> claude-sonnet-4；末尾的 [1m] 先去掉；变体词（-fast）保留。
func normalizeClaudeID(id string) string
```

规范化后的名字只有在目录里存在时才采用；目录里没有而原名存在时保留原名。

### 5.4 Responses 的两个特殊处理（阶段 3）

1. **旧 reasoning 被拒**：上游回 401 且响应体含 `does not belong to this connection` 时，不冷却、不换号、不重换 token。把 `input` 里 reasoning 项的 `encrypted_content` 字段删掉，在同一账号上重发一次。再被拒则回客户端 400 并说明原因。`COMET_STRIP_STALE_REASONING=0` 可关闭，关闭后直接回 400。请求不会被预先剥离，正常轮次保留 reasoning 连续性与缓存。
2. **item id 固定**：只对 `/v1/responses` 的流生效。按 `output_index` 记住 `response.output_item.added` 里的 id，把后续事件的 `item_id` 和 `output_item.done` 的 `item.id` 改写成它。实现为逐行扫描加原地拼接，只处理含 `"output_index"` 的行。它使这一条路径不再是纯零拷贝，所以提供 `COMET_PIN_ITEM_IDS=0` 关闭；默认开启，因为不开时 Codex 会把回答显示两遍。

### 5.5 响应透传（`stream.go`）

```go
// 把上游响应体拷给客户端。sse 为 true 时每次读到数据就 flush，并启用保活与空闲超时。
func (s *server) relay(w http.ResponseWriter, rc *http.ResponseController, up *http.Response, sse bool, st *streamState) (n int64, err error)

type streamState struct {
    mu        sync.Mutex  // 保护对 w 的写，保活定时器与拷贝循环共用
    boundary  bool        // 已写出的字节是否停在事件边界（以 "\n\n" 结尾）
    lastData  int64       // 上次收到上游数据的时间
    timer     *time.Timer // time.AfterFunc，不占常驻 goroutine
    tail      [2048]byte  // 流末尾的滚动窗口，结束后扫一次取 usage 写日志
}
```

- 拷贝循环：从池里取一个 32KB 缓冲，`Read`，`Write`，`Flush`，循环。不解析 SSE，不按行缓冲。
- 响应头：转发 `Content-Type`、`Content-Length`（非流式）、`x-request-id`、`x-github-request-id`、限流相关头；其余丢弃。SSE 时补 `Cache-Control: no-cache` 和 `X-Accel-Buffering: no`。
- 事件边界只看每次写出的数据是否以 `\n\n` 结尾，这是一次两字节比较。
- 每次写之前用 `ResponseController.SetWriteDeadline` 设 60 秒期限，清理读不动的客户端。

### 5.6 保活

- 只在上游响应头到达之后保活：SSE 流空闲超过 `COMET_KEEPALIVE`（默认 25 秒）且停在事件边界时，写一条 `: ping\n\n` 注释。
- 不做「上游响应头到达前先回 200」的提前提交。提前提交会让失败换号和真实状态码都失效，而 Copilot 的流式请求响应头回得很快，换不来什么。
- 非流式请求无法保活。README 里建议经过 CDN 的长请求使用流式。
- 实现用一个 `time.AfterFunc` 定时器，在收到数据时重置；它同时承担空闲超时的计时，所以每条流没有额外的常驻 goroutine。

### 5.7 重试、超时、取消

- 重试只发生在向客户端写出第一个字节之前。响应头一旦写出，任何错误都只能断开连接。
- 每个请求最多尝试 `COMET_MAX_TRIES`（默认 3）个账号。
- 所有尝试都失败时，返回最后一次上游响应的状态码和响应体（错误体最多缓存 64KB）。
- 没有可用账号时回 503，`Retry-After` 取最近一个冷却到期的剩余秒数。
- 请求体的重放：上游请求设置 `GetBody`，这样 HTTP/2 的 GOAWAY 和连接复用失败时 Transport 能自己重发。

| 超时 | 默认 | 说明 |
|---|---|---|
| 读客户端请求头 | 10 秒 | `ReadHeaderTimeout` |
| 读客户端请求体 | 60 秒 | `SetReadDeadline` |
| 等上游响应头，流式 | 120 秒 | 超时算可重试失败 |
| 等上游响应头，非流式 | 15 分钟 | 非流式的响应头要等模型全部生成完 |
| 流空闲 | 5 分钟 | 上游无数据则断开，防止保活把卡死的流无限挂住 |
| 客户端写 | 60 秒每次 | 见 5.5 |
| 优雅退出 | 60 秒 | 之后强制关闭 |

取消：上游请求的 context 派生自客户端请求的 context，客户端断开即取消上游。客户端取消不计入账号失败，日志里记状态 499。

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

请求体必须完整缓冲，因为换号重试要重放，字节级扫描也需要连续内存。成本靠三件事控制：

1. **单个上限**：`COMET_MAX_BODY`，默认 16MiB，超过回 413。有 `Content-Length` 时在读之前就拒绝。
2. **总量预算**：`COMET_BODY_BUDGET`，默认 128MiB。读请求体前按 `Content-Length` 申请额度，申请不到则等待最多 5 秒，然后回 503。没有 `Content-Length` 的请求按单个上限申请，读完后归还差额。这是防止少量大图请求把小内存机器撑爆的唯一手段。
3. **尽早释放**：请求体缓冲用引用计数。处理函数持有一个引用，直到确定不再重试（收到 2xx 响应头）；每次尝试的 body reader 持有一个引用，直到 Transport 调它的 `Close`。计数归零就归还缓冲和额度。这样一条持续几分钟的流不会一直占着它的请求体。

```go
type bodyBuf struct {
    b    []byte
    refs atomic.Int32
    cost int64 // 占用的预算额度
}
func (s *server) readBody(r *http.Request) (*bodyBuf, error)
func (b *bodyBuf) retain()
func (b *bodyBuf) release()                 // 归零时归还池与预算
func (b *bodyBuf) reader() io.ReadCloser    // Close 时 release
```

缓冲池按大小分级：16KB、64KB、256KB、1MB 各一个 `sync.Pool`。大于 1MB 的直接分配，用完不入池，避免池里长期滞留大块内存。

### 6.3 上游 Transport

所有账号共用一个 `http.Transport`，因为上游主机只有几个，HTTP/2 连接可以跨账号复用（鉴权在每个请求的头里）。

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
| `HTTP2.MaxReceiveBufferPerStream` | 1MiB | 限制慢客户端造成的积压；实现时确认所选 Go 版本的 Transport 遵守这个字段 |
| `TLSClientConfig.ClientSessionCache` | LRU，容量 16 | 重连时会话恢复 |

`Transport.HTTP2` 字段需要 Go 1.24 及以上，`go.mod` 写 `go 1.25`。这样不需要 `golang.org/x/net/http2`。

换 token 用另一个小 `http.Client`（同一个 Transport，整体超时 20 秒）。

### 6.4 不做压缩

上游请求固定 `Accept-Encoding: identity`，对客户端也不压缩。理由：
- SSE 保活要往流里插字节，压缩流插不了。
- 单核机器上 gzip 是最大的 CPU 开销来源。
- 公网部署前面总有一层 TLS 终结或 CDN，压缩交给它。

### 6.5 服务端

- `net/http` 自带的 `http.Server`，`MaxHeaderBytes` 64KB，`IdleTimeout` 120 秒，不设 `WriteTimeout`（流式响应由每次写的期限控制）。
- 同时支持 HTTP/1.1 和明文 HTTP/2（`Server.Protocols` 打开 `UnencryptedHTTP2`），前置代理用 h2c 回源时一条连接即可承载全部流。
- 并发上限 `COMET_MAX_CONCURRENCY`，默认 512，用带缓冲的 channel 实现；超过立即回 503。
- 路由用一个 `switch` 匹配路径，不用 `ServeMux` 的模式匹配，热路径上少一次分配。

### 6.6 热路径上不分配的地方

- 鉴权：对请求里的 key 做一次 SHA-256，与预先算好的摘要比较。
- 扫描：`scanTop` 返回定长数组，不建 map。
- 请求头：上游请求的 `http.Header` 预先按容量分配；静态头的值是常量切片，直接赋值而不调用 `Set`。
- 访问日志：手写 logfmt，追加到池化的 `[]byte`，一次 `Write`。不用 `log/slog`，因为它每条记录都有分配。
- 请求 id：`crypto/rand` 读 16 字节，手写十六进制编码到栈上数组。

### 6.7 基准测试（`bench_test.go`）

| 基准 | 断言目标 |
|---|---|
| `BenchmarkScanRequest`，分 1KB、100KB、5MB（含 base64 图片）三档 | 0 allocs/op；5MB 档以 GB/s 计 |
| `BenchmarkApplyEdits` | 1 alloc/op（目标缓冲来自池时为 0） |
| `BenchmarkNormalizeClaudeID` | 0 allocs/op |
| `BenchmarkPick`，分 1、10、100 个账号 | 0 allocs/op |
| `BenchmarkAuth` | 0 allocs/op |
| `BenchmarkRelaySSE`（内存管道，每块 200 字节） | 每块 0 allocs |
| `BenchmarkProxyEndToEnd`（httptest 假上游，并发 64） | 记录 B/op 与 allocs/op，作为回归基线 |

另有 `scripts/soak.sh`：对假上游开 200 条慢速流持续 5 分钟，读 `/stats` 里的内存数字，超过 60MB 则失败。CI 里不跑它，发版前手动跑。

---

## 7. 可观测性

### 7.1 `/healthz`
免鉴权。至少有一个账号可用时回 200 和 `ok`，否则回 503。不输出任何细节。

### 7.2 `/stats`
需鉴权，JSON。内容：
- 进程：启动时间、版本、goroutine 数、堆内存、在途请求数、请求体预算占用。
- 计数：按端点分的请求数、成功数、重试次数、无可用账号次数、各状态码次数。
- 账号列表：短 id、标签、类型、是否可用、账号级冷却剩余与原因、模型级冷却列表、成功与失败次数、在途数、套餐、额度剩余、额度重置日期、凭据到期时间、API 主机。
- 永远不出现 token 或其任何片段。

### 7.3 `/metrics`
需鉴权。手写 Prometheus 文本格式，十几个指标，一个函数拼字符串即可，不引入客户端库。
`comet_requests_total{endpoint,status}`、`comet_upstream_attempts_total{result}`、`comet_inflight`、`comet_accounts{state}`、`comet_body_budget_bytes`、`comet_stream_bytes_total`、`comet_token_refresh_total{result}`。
不做直方图，延迟看访问日志。

### 7.4 访问日志
每个请求一行 logfmt，写到 stderr：

```
ts=2026-12-03T10:00:00Z id=4f1c... ep=chat model=gpt-x up_model=gpt-x acct=ab12cd34 status=200 tries=1 stream=1 init=agent ttfb_ms=412 dur_ms=8731 in=18234 out=40211 in_tok=5120 out_tok=803
```

- `in_tok` 与 `out_tok` 来自流末尾 2KB 窗口的一次扫描，取不到就省略。不为了日志去解析每个事件。
- `COMET_LOG=access`（默认）、`error`（只记失败和账号事件）、`off`。
- 账号事件单独成行：加载、冷却及原因、凭据刷新失败。

---

## 8. 配置

没有配置文件。配置只有环境变量和三个标志；tokens 文件是唯一的文件。systemd 下用 `EnvironmentFile` 即可。优先级：标志高于环境变量，环境变量高于默认值。

### 8.1 最小启动

```sh
comet login     # 设备码登录，写入 ~/.config/comet/tokens
comet           # 监听 127.0.0.1:8787，回环地址免 key
```

或者不落盘：

```sh
COMET_TOKEN=gho_xxx comet
```

对外提供服务：

```sh
COMET_LISTEN=0.0.0.0:8787 COMET_API_KEYS=sk-my-key comet
```

### 8.2 子命令

| 命令 | 作用 |
|---|---|
| `comet` 或 `comet serve` | 启动服务 |
| `comet login` | 设备码登录并写入 tokens 文件 |
| `comet check` | 校验 tokens 文件里的每个账号，打印套餐与额度 |
| `comet version` | 版本与构建信息 |

### 8.3 常用配置

| 环境变量 | 标志 | 默认 | 说明 |
|---|---|---|---|
| `COMET_LISTEN` | `-listen` | `127.0.0.1:8787` | 监听地址；有 systemd 传入的 socket 时忽略 |
| `COMET_TOKENS_FILE` | `-tokens` | `~/.config/comet/tokens` | tokens 文件 |
| `COMET_TOKEN` | 无 | 空 | 直接给 token，逗号分隔，与文件合并 |
| `COMET_API_KEYS` | `-keys` | 空 | 客户端 key，逗号分隔 |
| `COMET_API_KEYS_FILE` | 无 | 空 | 客户端 key 文件，每行一个，热加载 |
| `COMET_NO_AUTH` | 无 | `0` | 允许在非回环地址上免 key |
| `COMET_MODEL_MAP` | 无 | 空 | 别名，`客户端名=Copilot名`，逗号分隔 |
| `COMET_LOG` | 无 | `access` | `access`、`error`、`off` |

### 8.4 调优配置

| 环境变量 | 默认 | 说明 |
|---|---|---|
| `COMET_MAX_TRIES` | `3` | 每个请求最多尝试的账号数 |
| `COMET_MAX_BODY` | `16MiB` | 单个请求体上限 |
| `COMET_BODY_BUDGET` | `128MiB` | 在途请求体总量上限 |
| `COMET_MAX_CONCURRENCY` | `512` | 并发请求上限 |
| `COMET_HEADER_TIMEOUT` | `120s` | 流式请求等上游响应头的上限 |
| `COMET_REQUEST_TIMEOUT` | `15m` | 非流式请求等上游响应头的上限 |
| `COMET_STREAM_IDLE_TIMEOUT` | `5m` | 流空闲上限 |
| `COMET_KEEPALIVE` | `25s` | SSE 保活间隔，`0` 关闭 |
| `COMET_DRAIN_TIMEOUT` | `60s` | 优雅退出等待时间 |
| `COMET_RELOAD_INTERVAL` | `5s` | tokens 文件检查间隔 |
| `COMET_COOLDOWN_402` | `6h` | 额度重置日期未知时的 402 冷却 |
| `COMET_STRIP_PARTS` | `1` | 剔除 chat 不支持的内容块 |
| `COMET_STRIP_STALE_REASONING` | `1` | 见 5.4 |
| `COMET_PIN_ITEM_IDS` | `1` | 见 5.4 |
| `COMET_CHAT_BRIDGE` | `0` | 见 2.3 |

### 8.5 应急覆盖

这些值会随 Copilot 客户端版本过时，或只在测试时用到。

| 环境变量 | 默认 |
|---|---|
| `COMET_USER_AGENT` | `copilot/1.0.75 (client/github/cli linux v24.16.0) term/unknown` |
| `COMET_INTEGRATION_ID` | `copilot-developer-cli` |
| `COMET_API_VERSION` | `2026-07-01` |
| `COMET_API_BASE` | 空，使用每个账号的 `endpoints.api` |
| `COMET_GITHUB_API` | `https://api.github.com` |
| `COMET_GITHUB_WEB` | `https://github.com` |
| `HTTPS_PROXY`、`NO_PROXY` | 标准库原生支持 |
| `GOMEMLIMIT`、`GOGC` | Go 运行时原生支持 |

---

## 9. 仓库、测试、CI、发布、部署

### 9.1 包结构

采用仓库根目录下的单个 `main` 包，不用 `internal/...`。理由：没有库的使用者；全部代码约四千行；分包只会为了跨包访问而导出一堆本应私有的类型。`go install github.com/<owner>/comet@latest` 可以直接用。

```
comet/
  go.mod                  # module 声明与 go 1.25，没有 require
  main.go                 # 子命令分发、监听、信号、优雅退出、socket 激活
  config.go               # Config 结构，环境变量与标志解析
  server.go               # 路由、鉴权、并发与预算限制、错误输出
  proxy.go                # handleGenerate、attempt、重试与换号
  headers.go              # 上游请求头
  body.go                 # scanRequest、各项改写、会话键、initiator
  jsonscan.go             # 字节级 JSON 扫描原语与片段拼接
  modelid.go              # 模型名规范化与别名表
  stream.go               # relay、保活、空闲超时、尾窗口、item id 固定
  account.go              # account、凭据交换与刷新、githubClient
  pool.go                 # pool、pick、冷却、tokens 文件热加载
  models.go               # 模型目录缓存与 /v1/models
  count.go                # count_tokens 本地估算
  login.go                # login 与 check 子命令
  stats.go                # 计数器、/healthz、/stats、/metrics、访问日志
  bufpool.go              # 分级缓冲池、bodyBuf、预算
  bridge.go               # 阶段 4：chat 到 responses 的桥
  *_test.go
  fakeupstream_test.go    # 假 GitHub 与假 Copilot
  bench_test.go
  deploy/
    comet.service
    comet.socket
    comet.env.example
    Dockerfile
  scripts/soak.sh
  .github/workflows/ci.yml
  .github/workflows/release.yml
  README.md
  README.zh-CN.md
  DESIGN.md
  LICENSE
```

### 9.2 `count_tokens` 的估算（`count.go`）

- 遍历请求体里的字符串值（`system`、消息文本、工具声明、工具调用参数），不计 JSON 结构字符。
- ASCII 文本按每 4 字节一个 token，非 ASCII 按每个字符一个 token；每条消息加 4；每张图片按固定值。
- 返回 `{"input_tokens": N}`。README 里写明这是估算值，用途是让 Claude Code 的上下文管理能工作。

### 9.3 测试策略

全部用标准库的 `testing` 与 `httptest`，不联网。

`fakeupstream_test.go` 提供一个可编排的假上游，同时扮演 GitHub 和 Copilot：
- `/copilot_internal/v2/token`、`/copilot_internal/user`、`/login/device/code`、`/login/oauth/access_token`。
- `/models`（带 `supported_endpoints`）、`/chat/completions`、`/responses`、`/v1/messages`、`/embeddings`。
- 每个 token 可设置一个响应脚本：状态码序列、`Retry-After`、响应头延迟、SSE 分块与块间延迟、中途断流。
- 记录收到的每个请求的头和体，供断言。

必须覆盖的用例：

| 领域 | 用例 |
|---|---|
| 凭据 | OAuth 走交换；PAT 不走交换且用 `userInfo` 的 `endpoints.api`；交换 404 则停用；并发请求只交换一次；到期前刷新；纯文本错误体不被当成 JSON 错误 |
| 请求头 | 两种凭据都带 CLI 身份；三个 id 同值；客户端发的值优先；客户端凭据头不转发；白名单之外的头不转发 |
| 请求体 | 模型改名后其余字节逐字不变；`stop` 字符串变列表；无 `tools` 时删 `tool_choice`；不支持的块被剔除；三种协议的 initiator 判定；vision 标记；无改写时发出的就是原字节 |
| 扫描器 | 转义引号、嵌套、重复键、截断输入、超深嵌套；`FuzzScanTop` 与 `encoding/json` 的结果比对 |
| 号池 | 同会话固定同账号；账号冷却后会话移到次优账号，恢复后回来；402 只冷却该模型；429 遵守 `Retry-After`；全部冷却时 503 带 `Retry-After`；模型不在某账号目录里时跳过它 |
| 重试 | 5xx 换号成功；400 不重试且原样返回；响应头写出后断流不重试；OAuth 的 401 同账号重换一次；旧 reasoning 的 401 剥离后重发一次 |
| 流 | 字节级逐字透传；保活只出现在事件边界；空闲超时断开；客户端断开后上游请求被取消；慢客户端不造成无界积压 |
| 热加载 | 增删 token 后保留的账号状态不变；文件读失败保留现有账号 |
| 鉴权 | 三种 key 写法；错误 key 回 401；非回环无 key 拒绝启动 |
| 泄漏检查 | 测试期间捕获全部日志输出，断言不含任何测试 token 的子串 |
| 登录 | `authorization_pending`、`slow_down`、成功、被拒；文件权限 0600 |

时间相关的逻辑通过注入的 `now func() time.Time` 测试，不 `sleep`。

### 9.4 CI（`.github/workflows/ci.yml`）

- 触发：push 与 pull request。
- 步骤：`gofmt -l` 无输出；`go vet ./...`；`go test ./...`；`go test -race ./...`；`go test -run=^$ -bench=. -benchtime=1x`（只确认基准能跑）。
- 构建矩阵：`linux` 与 `darwin`，各 `amd64` 与 `arm64`，`CGO_ENABLED=0 go build`。
- 静态链接守卫：linux 构建后用 `file` 断言产物是 statically linked。
- 只用 `actions/checkout` 与 `actions/setup-go`。

### 9.5 发布（`.github/workflows/release.yml`）

不用 goreleaser。打 `v*` 标签时触发，矩阵同上，每个目标执行：

```sh
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$TAG" -o comet
```

打成 `comet_<tag>_<os>_<arch>.tar.gz`，生成 `SHA256SUMS`，用 `gh release create` 上传。

### 9.6 Dockerfile

两阶段：`golang` 镜像里构建，产物放进 `scratch`。

- 运行阶段需要从构建阶段拷贝 CA 证书（`/etc/ssl/certs/ca-certificates.crt`），因为要访问 HTTPS 上游。
- 以非 root 的数字 UID 运行。
- 容器内默认 `COMET_LISTEN=0.0.0.0:8787`、`COMET_TOKENS_FILE=/data/tokens`，`/data` 作为卷。
- 容器里监听的不是回环地址，所以必须配 `COMET_API_KEYS`，否则按 2.4 拒绝启动。

### 9.7 systemd 与 socket 激活

- `main.go` 的 `listen` 函数：`LISTEN_PID` 等于自身 pid 且 `LISTEN_FDS` 大于等于 1 时，从 fd 3 起用 `net.FileListener` 接管；否则自己绑定 `COMET_LISTEN`。约二十行，不需要任何 systemd 库。
- `comet.socket`：`ListenStream=127.0.0.1:8787`，`Backlog=4096`。
- `comet.service`：`DynamicUser=yes`、`EnvironmentFile=/etc/comet/comet.env`、`Environment=GOMEMLIMIT=384MiB`、`MemoryMax=512M`、`LimitNOFILE=65536`、`Restart=always`、`TimeoutStopSec=75`，外加 `ProtectSystem=strict`、`NoNewPrivileges=yes` 等加固项。tokens 文件用 `LoadCredential=` 或只读路径提供。
- socket 激活的好处是重启期间监听 socket 由 systemd 持有，新连接排队而不是被拒绝。
- 优雅退出：收到 `SIGTERM` 后先关闭监听，再 `Shutdown` 等在途请求最多 `COMET_DRAIN_TIMEOUT`，然后强制关闭。
- 不提供双实例轮换的模板单元。内部的旧代理用了它，但对一个小型代理来说，socket 激活加优雅退出已经够用，双实例只增加部署复杂度。

---

## 10. 安全

1. **token 不进日志**。账号在日志、`/stats`、错误信息里只以短 id 出现。上游错误体写日志前截断到 300 字节。测试里有泄漏检查（见 9.3）。
2. **常数时间比较**。启动时对每个配置的 key 算 SHA-256；请求时对传入的 key 算一次，与所有摘要逐个做 `subtle.ConstantTimeCompare`，不提前返回。先哈希是为了让比较长度固定。
3. **默认不裸奔**。非回环地址且没有 key 时拒绝启动。
4. **请求大小限制**。请求头 64KB；请求体单个上限与总量预算（见 6.2）；JSON 嵌套深度上限 256，超过回 400。
5. **上游主机校验**。`endpoints.api` 必须是 https 且主机在允许的后缀内（见 3.4）。
6. **请求头白名单**。客户端的 `Authorization`、`Cookie`、`X-Forwarded-*` 等不会到达上游。
7. **文件权限**。`comet login` 写 0600；启动时 tokens 文件对其他用户可读则打印警告。
8. **管理端点需鉴权**。`/stats` 与 `/metrics` 与推理端点用同一组 key；`/healthz` 不泄露细节。
9. **仓库卫生**。示例里只有占位符；CI 里加一步 grep，发现 `gho_`、`ghu_`、`github_pat_` 后跟 20 个以上字符就失败。
10. **panic 隔离**。处理函数顶层 `recover`，回 500 并记录不含请求体的堆栈。

README 里要写明：本项目使用的是 Copilot 的内部接口和官方客户端的身份标识，使用者需自行确认符合 GitHub 的服务条款。

---

## 11. 分阶段实施计划

### 阶段 1：MVP
范围：`/v1/chat/completions`、`/v1/models`、号池、流式透传。

1. `config.go`、`main.go`：配置解析、监听、信号、优雅退出。
2. `jsonscan.go`、`bufpool.go`：扫描原语、片段拼接、分级缓冲池、`bodyBuf` 与预算。先写，带模糊测试。
3. `account.go`：两种凭据、交换与懒刷新、`endpoints.api` 校验。
4. `pool.go`：tokens 文件解析与热加载、rendezvous 选择、账号级与模型级冷却。
5. `headers.go`、`body.go`：CLI 身份头、模型改名、initiator、vision、会话键。
6. `proxy.go`、`stream.go`：尝试循环、换号、透传、保活、空闲超时。
7. `models.go`：目录缓存与 `/v1/models`。
8. `server.go`、`stats.go`：鉴权、`/healthz`、`/stats`、访问日志。
9. `fakeupstream_test.go` 与阶段 1 的全部用例；CI 工作流。

完成标准：一个 chat 客户端用支持 `/chat/completions` 的模型能流式对话；两个账号时 429 自动换号；基准里扫描与透传零分配。

### 阶段 2：Responses、Messages、Embeddings
1. 增加三个端点的路由与各自的 initiator、vision 规则。
2. `modelid.go`：Claude 名规范化与别名表。
3. 按 `supported_endpoints` 校验协议，不匹配回 400。
4. `count.go`：`count_tokens` 估算。
5. Anthropic 形状的错误输出。
6. 用真实账号实测并记录：`/v1/messages` 需要与接受的 `anthropic-*` 头；Claude 模型的 `supported_endpoints` 实际取值。

完成标准：Claude Code 与 Codex 分别指向 comet 能完成带工具调用的多轮会话。

### 阶段 3：兼容性修补、登录、部署物
1. `login.go`：`comet login` 与 `comet check`。
2. Responses 的旧 reasoning 重发与 item id 固定。
3. chat 的 `stop` 列表化、`tool_choice` 清理、内容块剔除；Responses 的 `prompt_cache_key` 注入。
4. 402 后异步取 `quota_reset_date`；`/stats` 里的额度信息。
5. `/metrics`、访问日志里的 token 数。
6. `deploy/` 下的 systemd 单元与 Dockerfile；发布工作流；中英文 README。
7. `scripts/soak.sh` 与内存目标的验证。

### 阶段 4：可选的 chat 到 responses 桥
按 2.3 实现，默认关闭。在阶段 1 到 3 稳定并有用户明确需要之后再做。

---

## 12. 待实测清单

2026-12-03 用一个个人版（individual）细粒度 PAT 实测，结果如下。

| 条目 | 结果 |
|---|---|
| PAT 配 `copilot-developer-cli` 身份调用三种协议 | 通过：`/chat/completions`（JSON 与 SSE）、`/responses`（JSON 与 SSE）、`/v1/messages`（JSON 与 SSE）都回 200 |
| `/v1/messages` 带 `anthropic-version` 与 `anthropic-beta` | 原样转发即可，上游接受 |
| Claude 模型是否接受 `/chat/completions` | 接受：`/models` 里 Claude 系的 `supported_endpoints` 同时列出 `/v1/messages` 与 `/chat/completions` |
| `X-GitHub-Api-Version: 2026-07-01` 与 CLI 的 User-Agent | 被接受 |
| 模型名规范化 | `claude-haiku-4-5-20251001` 改写为 `claude-haiku-4.5` 后回 200 |
| 端点不匹配回 400 | 生效（`gpt-5.4-nano` 只走 `/responses`） |
| X-Initiator | 最后一条是工具结果时发 `agent`，上游正常应答 |
| `/embeddings` | **新发现**：上游只收数组形式的 `input`，字符串回裸 400。comet 现在把字符串包成数组 |
| Gemini 模型经 chat | 回 200，响应带 `reasoning_opaque`（见第 13 节） |
| 402 | 未能复现：高级额度已为负，高级模型仍回  200（账号允许超额），402 路径只有测试覆盖 |
| OAuth（`gho_`）交换 | 未实测：手上没有 OAuth token |
| `MaxReceiveBufferPerStream` 在客户端侧是否生效 | 未实测 |
