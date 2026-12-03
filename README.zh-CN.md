# comet

GitHub Copilot 反向代理：把一个或多个 Copilot 订阅以 OpenAI / Anthropic 兼容接口暴露出来，只做这一件事。

- **只做 Copilot**：不接其它上游，也没有 provider 抽象层。
- **零运行时依赖**：编译成一个约 7MB 的静态二进制（`CGO_ENABLED=0`），不需要 libc，也不加载任何动态库。目前只用到了 Go 标准库。
- **高性能、低占用**：请求体按字节扫描，从不完整解码；响应直接流式透传；上游走 HTTP/2 长连接。空闲时 RSS 约 20MB。
- **配置少**：有一个 token 和一个监听地址就能跑。

架构设计见 [DESIGN.md](DESIGN.md)。

## 快速开始

```sh
curl -fsSL https://raw.githubusercontent.com/comet-proxy/comet/main/install.sh | sh
# 可选参数：sh -s -- --version v0.1.0 --dir ~/.local/bin --systemd
# 也可以从源码装：go install github.com/comet-proxy/comet@latest

comet login     # 设备码登录，token 写入 ~/.config/comet/tokens
comet           # 监听 127.0.0.1:8787；回环地址不需要 key
```

如果不想用 tokens 文件，直接运行 `COMET_TOKEN=gho_xxx comet`。

要对外提供服务就必须配置 key，不配 comet 会拒绝启动：

```sh
COMET_LISTEN=0.0.0.0:8787 COMET_API_KEYS=sk-my-key comet
```

客户端这样配置：

- OpenAI 类客户端：`OPENAI_BASE_URL=http://host:8787/v1`
- Claude Code：`ANTHROPIC_BASE_URL=http://host:8787`

## 要点

- **接口**：`/v1/chat/completions`、`/v1/responses`、`/v1/responses/compact`、`/v1/messages` 原样透传（`/responses/compact` 目前 Copilot 上游返回 404，comet 照原样转发），不做协议互转。模型调错了端点时，comet 返回 400 并指明该用哪个端点。`count_tokens` 在本地估算，`/v1/models` 返回所有账号合并后的模型目录。
- **Gemini API**：
  - google-genai SDK、gemini-cli 这类 Gemini 客户端把地址指向 `http://host:8787` 就能用 Copilot 的模型。key 放在 `x-goog-api-key`、`?key=` 或其它常用头里都行。
  - comet 把请求翻译成 Copilot 的 `/chat/completions`，响应再转回 Gemini 格式。流式支持 SSE（`alt=sse`）和 JSON 数组两种形式。
  - **`thoughtSignature` 双向对应**：上游返回的 `reasoning_opaque` 转成 `thoughtSignature` 给客户端，下一轮再原样带回上游。会话粘性保证多轮对话落在签名所属的同一账号上。
  - 工具 schema 会自动清洗成 Copilot 的 Gemini 模型能接受的形状，函数名会改成合法名字并在响应里还原。
  - Copilot 对 Gemini 模型不认 `response_format`，所以要求 JSON 输出时，comet 会把 schema 同时写进 system 提示词。
  - 不支持 `cachedContent`、除 googleSearch 以外的内置工具（codeExecution、urlContext 等）、`candidateCount` 大于 1。Word 文档、视频、`fileData` 链接和 googleSearch 由下面的可选功能处理。
  - 只走 `/responses` 的 GPT-5 系模型从这个入口调用会返回 400。
- **凭据**：
  - `gho_` / `ghu_` 会被换成 Copilot 短时 token，并在过期前自动刷新。
  - `github_pat_`（细粒度 PAT）不能换 token，comet 直接把它当 Bearer，发往该账号自己的 `endpoints.api`。
- **号池**：
  - 会话粘性：同一会话固定走同一个账号，让 Copilot 的提示词缓存保持命中。
  - 失败换号：只在客户端收到第一个字节之前换。
  - 冷却规则：429 按 `Retry-After` 冷却整个账号；402（额度用完）只冷却该账号上的这个模型，直到额度重置日。
  - tokens 文件热加载，`SIGHUP` 也会触发重新加载。
- **X-Initiator**：如果最后一轮是工具结果而不是用户输入，comet 发 `agent`，与 Copilot 自家客户端的行为一致。
- **可观测**：`/healthz`（免鉴权），以及需要 key 的 `/stats`（JSON）和 `/metrics`（Prometheus 文本格式）。访问日志每个请求一行 logfmt，任何地方都不会出现 token。
- **安装脚本**：`install.sh` 自动识别系统（linux、darwin）和架构（amd64、arm64），从 GitHub Release 下载对应的二进制，并用 `SHA256SUMS` 校验。默认装到 `/usr/local/bin`，需要时会用 sudo。Linux 上加 `--systemd` 会顺带装好 systemd 单元和 `/etc/comet` 下的配置文件。curl 和 wget 都能用。
- **部署**：
  - systemd：`deploy/` 下提供 socket 激活单元，重启期间新连接排队，不会被拒。
  - Docker：`deploy/Dockerfile`，基于 scratch 镜像。

## 可选功能

每项功能都有独立开关。默认开启的标准是：行为确定、不依赖 comet 二进制之外的任何东西、能修好原本会失败的请求。达不到这个标准的默认关闭。

| 功能 | 开关 | 默认 | 理由 |
|---|---|---|---|
| 超长上下文报错改写 | `COMET_CONTEXT_ERRORS` | **开** | Copilot 对超长提示词返回 `model_max_prompt_tokens_exceeded`，客户端都不认识。comet 把它改写成各协议自己的报错，客户端就会自动压缩历史：OpenAI/Codex 用 `context_length_exceeded`，Anthropic/Claude Code 用 `prompt is too long: N tokens > M maximum`，Gemini 用 `The input token count (N) exceeds …`。只改写报错，没有风险。 |
| Word 转文本 | `COMET_DOCX_TEXT` | **开** | Gemini 入口的 `.docx` 内联数据转成纯文本，保留段落、表格和换行，上限 1 MiB。纯 Go 实现，有 zip 炸弹防护。不开的话文档只会变成一段占位说明。 |
| 本地超限预检 | `COMET_CONTEXT_CHECK` | 关 | 按估算 token 数和模型目录里的 `max_prompt_tokens` 在本地拒绝。Copilot 自己 1 秒内就会拒绝真正超限的请求；估算本来不精确；目录里的上限也不是每个模型都严格执行（实测 Claude 接受了 18 万 token，而目录写的是 12.8 万）。收益小，还可能误拒正常请求。 |
| 视频抽帧 | `COMET_VIDEO_FRAMES` | 关 | Gemini 入口的 `video/*` 均匀抽帧，每 16 帧拼成一张 4x4 宫格 JPEG，最多 `COMET_VIDEO_MAX_SHEETS` 张，并附说明告诉模型没有音轨。需要宿主机装 ffmpeg 和 ffprobe，比较耗 CPU。播放列表和 concat 脚本一律拒绝，ffmpeg 只允许读本地文件。 |
| 下载 `fileData` 链接 | `COMET_FETCH_URLS` | 关 | 下载 http(s) 链接的 `fileData`，按内联数据处理：图片、视频（配合抽帧）、docx、文本和 JSON。这会让 comet 去访问客户端指定的地址，所以要手动开启。内网、回环、链路本地和 CGNAT 地址在建立连接时拦截，重定向和 DNS 重绑定也在拦截范围内。限额：单个文件 `COMET_FETCH_MAX_BYTES`，每个请求最多 10 个文件、合计 64 MiB。链接的查询串不会写进日志，也不会出现在发给模型的说明里。 |
| 联网搜索 | `COMET_WEB_SEARCH` | 关 | 每次搜索都是一次额外的 Copilot 请求，消耗额度和时间。 |

**联网搜索的做法**
- Copilot 没有 googleSearch 工具。开启后，Gemini 请求里的 googleSearch 会换成一个 `web_search(query)` 函数。
- 模型调用这个函数时，comet 用 `COMET_SEARCH_MODEL`（默认 gpt-6-luna）通过 Copilot 自己的 Responses `web_search` 去搜，把结果接进对话后再问一次模型，最多 `COMET_SEARCH_MAX_ROUNDS` 轮。
- 客户端只看到一次完整的回答：每一轮的正文都在，隐藏的函数调用不会出现；结尾附带 `groundingMetadata`，列出搜索词和来源。
- 流式输出照常实时推送，搜索期间发保活。
- 用量是各轮之和，搜索模型消耗的 token 计入 `promptTokenCount`。
- Codex 的 `POST /v1/alpha/search` 也用同样的方式搜索。
- 如果客户端自己声明了名为 `web_search` 的函数，comet 注入的那个改名为 `comet_web_search`。

## 配置

所有配置都通过环境变量设置。命令行参数只有 `-listen`、`-tokens`、`-keys`，分别覆盖 `COMET_LISTEN`、`COMET_TOKENS_FILE`、`COMET_API_KEYS`。大小可以写 `KiB`、`MiB`、`GiB`（`K`、`M`、`G` 等价）；时长用 Go 写法，比如 `90s`、`15m`。启动日志会列出当前开启的可选功能。

| 变量 | 默认值 | 说明 |
|---|---|---|
| **服务与账号** | | |
| `COMET_LISTEN` | `127.0.0.1:8787` | systemd socket 激活时忽略 |
| `COMET_TOKENS_FILE` | `~/.config/comet/tokens` | 设置了 `$XDG_CONFIG_HOME` 时用 `$XDG_CONFIG_HOME/comet/tokens` |
| `COMET_TOKEN` | – | 逗号分隔的 token，与 tokens 文件合并使用 |
| `COMET_API_KEYS` | – | 逗号分隔的客户端 key，放在 `Authorization: Bearer`、`x-api-key` 或 `api-key` 里；Gemini 路径也接受 `x-goog-api-key` 和 `?key=` |
| `COMET_API_KEYS_FILE` | – | 每行一个 key，热加载，与 `COMET_API_KEYS` 合并 |
| `COMET_NO_AUTH` | `0` | 允许在非回环地址上不配 key |
| `COMET_MODEL_MAP` | – | 模型别名，如 `gpt-4o=gpt-4.1,fast=claude-haiku-4.5` |
| `COMET_RELOAD_INTERVAL` | `5s` | 检查 tokens 文件和 key 文件变化的间隔 |
| **限额与超时** | | |
| `COMET_MAX_TRIES` | `3` | 每个请求最多尝试的账号数 |
| `COMET_MAX_BODY` | `16MiB` | 单个请求体上限，超过返回 413 |
| `COMET_BODY_BUDGET` | `128MiB` | 内存中同时持有的请求体总量，满了返回 503 |
| `COMET_MAX_CONCURRENCY` | `512` | 同时处理的请求数，超过返回 503 |
| `COMET_HEADER_TIMEOUT` | `120s` | 流式请求等待上游响应头的时间 |
| `COMET_REQUEST_TIMEOUT` | `15m` | 非流式请求的超时 |
| `COMET_STREAM_IDLE_TIMEOUT` | `5m` | 流式响应空闲超时 |
| `COMET_KEEPALIVE` | `25s` | 在 SSE 事件边界发 `: ping`；设为 `0` 关闭 |
| `COMET_DRAIN_TIMEOUT` | `60s` | 优雅退出时等待在途请求的时间 |
| `COMET_COOLDOWN_402` | `6h` | 拿不到额度重置日时，402 的冷却时长 |
| **日志** | | |
| `COMET_LOG` | `access` | `access`、`error` 或 `off`（logfmt 格式） |
| `COMET_LOG_FILE` | – | 日志写入这个文件而不是 stderr（systemd 下 stderr 由 journald 管理） |
| `COMET_LOG_MAX_SIZE` | `64MiB` | 文件写到这个大小就轮转，最小 1 MiB |
| `COMET_LOG_MAX_FILES` | `5` | 保留的轮转文件数（`comet.log.1` 到 `.5`），更旧的删除，日志总量不超过约（份数+1）×大小。`SIGHUP` 会重新打开文件，方便配合外部 logrotate |
| **请求处理** | | |
| `COMET_STRIP_PARTS` | `1` | Copilot 不收的内容（音频、文件）换成占位说明；设为 `0` 则返回 400 |
| `COMET_STRIP_STALE_REASONING` | `1` | Responses：遇到过期的 `encrypted_content` 时去掉后重试 |
| `COMET_PIN_ITEM_IDS` | `1` | Responses：保持流里输出条目的 id 一致 |
| `COMET_CONTEXT_ERRORS` | `1` | 按各协议格式改写 Copilot 的超长上下文报错 |
| `COMET_CONTEXT_CHECK` | `0` | 估算超出目录上限时在本地拒绝 |
| `COMET_DOCX_TEXT` | `1` | Gemini：Word 文档转纯文本 |
| `COMET_VIDEO_FRAMES` | `0` | Gemini：视频转宫格图（需要 ffmpeg） |
| `COMET_FFMPEG`、`COMET_FFPROBE` | `ffmpeg`、`ffprobe` | 两个程序的路径 |
| `COMET_VIDEO_MAX_SHEETS` | `4` | 每段视频最多几张宫格图（每张 16 帧） |
| `COMET_FETCH_URLS` | `0` | Gemini：下载 `fileData` 的 http(s) 链接（只允许公网地址） |
| `COMET_FETCH_MAX_BYTES` | `20MiB` | 单个下载文件的上限 |
| **联网搜索** | | |
| `COMET_WEB_SEARCH` | `0` | 在 Gemini 入口模拟 googleSearch，并提供 `/v1/alpha/search` |
| `COMET_SEARCH_MODEL` | `gpt-6-luna` | 执行搜索的 Copilot 模型，必须支持 `/responses` |
| `COMET_SEARCH_MAX_ROUNDS` | `2` | 每个请求最多搜几轮；最后一轮会提示模型直接作答 |
| `COMET_SEARCH_TIMEOUT` | `60s` | 单次搜索的超时 |
| `COMET_SEARCH_CONTEXT_SIZE` | `low` | `web_search` 的 `search_context_size`：`low`、`medium` 或 `high` |
| `COMET_SEARCH_REASONING_EFFORT` | `low` | 搜索模型的推理强度 |
| **上游身份**（内置值过时后覆盖） | | |
| `COMET_USER_AGENT` | Copilot CLI 的 UA | |
| `COMET_INTEGRATION_ID` | `copilot-developer-cli` | |
| `COMET_API_VERSION` | `2026-07-01` | `X-GitHub-Api-Version` |
| `COMET_API_BASE` | – | 强制使用指定的 Copilot API 地址，不用各账号自己的 `endpoints.api` |
| `COMET_GITHUB_API` | `https://api.github.com` | token 交换和账号信息 |
| `COMET_GITHUB_WEB` | `https://github.com` | 设备码登录 |
| `HTTPS_PROXY`、`GOMEMLIMIT` | | 标准变量（下载 `fileData` 时不走 `HTTPS_PROXY`） |
| **安装脚本 install.sh** | | |
| `COMET_VERSION` | 最新版 | 等同 `--version` |
| `COMET_INSTALL_DIR` | `/usr/local/bin` | 等同 `--dir` |
| `COMET_DOWNLOAD_BASE` | GitHub Releases | 发布文件的镜像地址 |
| `COMET_RAW_BASE` | raw.githubusercontent.com | systemd 单元文件的镜像地址 |

## 声明

comet 调用的是 Copilot 的内部接口，并使用 Copilot 官方工具的客户端标识。请自行确认你的用法符合 GitHub 服务条款。每个账号的用量都计入它自己的 Copilot 套餐。
