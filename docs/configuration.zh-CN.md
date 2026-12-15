# 配置

[English](configuration.md) · [README](../README.zh-CN.md)

所有配置都通过环境变量设置。命令行参数只有 `-listen`，覆盖 `COMET_LISTEN`。不需要配置 token 或 key：每个客户端自带 GitHub token（见 README 的“凭据”）。大小可以写 `KiB`、`MiB`、`GiB`（`K`、`M`、`G` 等价）；时长用 Go 写法，比如 `90s`、`15m`；开关取 `1`/`true`/`yes`/`on` 或 `0`/`false`/`no`/`off`（不分大小写）。启动日志会列出当前开启的可选功能。

无法解析的值不会被当成“关”：comet 输出一条 `config warning`，注明变量名，并使用默认值。`comet serve` 启动时还会对每个它不认识的 `COMET_*` 变量各警告一次，比如拼写错误（`COMET_KEEPALIVES`，会附上最接近的已知变量名）或旧版本才读取的变量。警告从不让 comet 停止运行；即使 `COMET_LOG=off` 也会输出：写入日志，设了 `COMET_LOG_FILE` 时还会同时写到 stderr，所以在 systemd 下无论哪种情况都能在 journal 里看到。未知变量的警告不会带出变量的值。

## 变量

| 变量 | 默认值 | 说明 |
|---|---|---|
| **服务** | | |
| `COMET_LISTEN` | `127.0.0.1:8787` | systemd socket 激活时忽略 |
| `COMET_MODEL_MAP` | – | 模型别名，如 `gpt-4o=gpt-4.1,fast=claude-haiku-4.5`；不用于 `/v1/images/*` 请求 |
| **限额与超时** | | |
| `COMET_MAX_BODY` | `16MiB` | 单个请求体上限，超过返回 413 |
| `COMET_BODY_BUDGET` | `128MiB` | 内存中同时持有的请求体总量，满了返回 503。所有账号共用：一个客户端发很多大请求体，可能把它占满，影响所有人 |
| `COMET_MAX_CONCURRENCY` | `512` | 同时处理的请求数（所有账号合计），超过返回 503 |
| `COMET_ACCOUNT_CONCURRENCY` | `0` | 单个账号（一个客户端 token）同时处理的请求数上限，免得一个客户端占满 `COMET_MAX_CONCURRENCY` 的全部名额；`0` 不限制。客户端各用各的 token 时值得设；前面有网关、所有人的请求共用一个 token 时不要设。超过时下一个请求返回 429 和 `Retry-After: 1`，错误格式是各协议表示限流的格式（OpenAI `rate_limit_exceeded`、Anthropic `rate_limit_error`、Gemini `RESOURCE_EXHAUSTED`），且不占全局名额。它只限制并发，不限速率，也不是配额。覆盖的请求与 `COMET_MAX_CONCURRENCY` 相同（各 POST 端点、Gemini 的 `generateContent` / `streamGenerateContent` / `countTokens`、`/v1/alpha/search`）；请求从开始算到结束，整个流都算在内。不小于 `COMET_MAX_CONCURRENCY` 时永远不会生效。和 `COMET_MAX_CONCURRENCY` 一样，每个实例各自计数：`comet@a` 和 `comet@b` 共用一个 socket 时，一个账号最多可能同时有两倍的请求，`comet swap` 让旧的一对实例收尾期间还会更多。拒绝次数记在 `/stats` 的 features 和 `comet_feature_total` 的 `account_conc_refused` 里，也按端点记为状态 429，并写一行访问日志，带 `tries=0` 和 `err="account concurrency limit"`，以区别于 Copilot 自己的 429 |
| `COMET_UPSTREAM_CONNS` | `4` | 到 Copilot 的 HTTP/2 连接数（最多 64），请求分摊在上面。一条连接断了，上面的请求会一起失败；连接多一些，每次受影响的就少一些。`1`：全部走一条 |
| `COMET_HEADER_TIMEOUT` | `10m` | 流式请求等待上游响应头的时间（推理模型可能迟迟不回头：gpt-5.4-nano 实测 30 秒，Gemini 思考模型在负载高时超过 5 分钟） |
| `COMET_REQUEST_TIMEOUT` | `15m` | 非流式请求的超时 |
| `COMET_STREAM_IDLE_TIMEOUT` | `5m` | 响应空闲超时：收到响应头后上游这么久没有新数据就断开（流式和非流式都适用）；断开的流以该协议的错误事件结束 |
| `COMET_KEEPALIVE` | `25s` | 客户端这么久没收到任何字节时，在 SSE 事件边界发 `: ping`，不管上游是否还在发数据（Gemini 流发空文本块或空白）；设为 `0` 关闭。chat、Responses、messages 的流式响应头等上游的第一批字节一起发，从请求算起最多等这么久（开着 `COMET_STREAM_EARLY_COMMIT` 时也不超过它），这样上游一个字节都没发就结束时还能回 HTTP 错误；设为 `0` 时立刻发 |
| `COMET_STREAM_EARLY_COMMIT` | `20s` | 流式请求等上游响应头超过这个时间，就先发响应头和保活；设为 `0` 关闭 |
| `COMET_DRAIN_IDLE` | `5s`（`comet@.service` 里是 `15s`） | 退出时，在这段时间内给已有长连接上的请求回 `Connection: close`，让客户端自己弃用这些连接，避免和服务端关闭空闲连接撞上；没有空闲连接时提前结束。只在 socket 激活时生效（comet 自己占端口时缩到 1 秒，因为这期间新连接会被拒绝） |
| `COMET_DRAIN_TIMEOUT` | `60s`（`comet@.service` 里是 `10m`） | 退出时等待在途请求的时间，到时强制断开。单实例时新连接要排队等这么久；双实例（`comet swap`）时由另一个实例接新连接，所以可以设得长 |
| **日志** | | |
| `COMET_LOG` | `access` | `access`、`error` 或 `off`（logfmt 格式）。访问日志每行有 `status`、`tries`、`ttfb_ms`（上游响应头时间）、`dur_ms`、字节数；从响应里读出的 `in_tok`、`out_tok`、`cached_tok`、`reason_tok` 和 `finish`（结束原因，比如 `length`、`max_tokens`、`incomplete`、`MAX_TOKENS`）；以及请求设定的输出上限 `max_out`。对照 `finish` 和 `max_out` 就能看出回答是不是写满上限被截断，`/stats` 里的 `truncated_outputs` 统计这类请求。chat、Responses、messages 的流没有以最后一个事件结束、comet 补了错误时，有 `cut`（`eof`、`reset`、`idle`、`no_events`），`/stats` 里的 `stream_cuts` 统计这类请求。开着 `COMET_STREAM_CONTINUE` 的 Gemini 流断过时，有 `cont`（流续写的事件）。上游返回错误时有 `gh_req`，即 GitHub 的 `X-Github-Request-Id`。comet 因 `COMET_ACCOUNT_CONCURRENCY` 自己拒绝的请求是 `status=429 tries=0 err="account concurrency limit"` |
| `COMET_LOG_FILE` | – | 日志写入这个文件而不是 stderr（systemd 下 stderr 由 journald 管理） |
| `COMET_LOG_MAX_SIZE` | `64MiB` | 文件写到这个大小就轮转，最小 1 MiB |
| `COMET_LOG_MAX_FILES` | `5` | 保留的轮转文件数（`comet.log.1` 到 `.5`），更旧的删除，日志总量不超过约（份数+1）×大小。`SIGHUP` 会重新打开文件，方便配合外部 logrotate。双实例（`comet@a`、`comet@b`）时用 journald，或者每个实例一个文件：两个进程不能轮转同一个文件 |
| **诊断** | | |
| `COMET_CAPTURE_DIR` | –（关） | Copilot 以 4xx 拒绝的请求（401/402/403/429 除外），把请求体存成 JSON 文件放在这里，用来复现问题。相对路径按 systemd 的 `$STATE_DIRECTORY` 解析，写 `captures` 就落在 `/var/lib/comet/captures`（`comet@` 实例是 `/var/lib/comet-<实例>/captures`；v0.7.3 之前是 `/var/lib/comet/<实例>/captures`，旧文件留在原处） |
| `COMET_SHARED_DIR` | –（关；systemd 单元里是 `/run/comet`） | 各实例共享每个 token 的 Copilot 凭据和模型目录的目录，新起或重启的实例不用再重新获取。文件名是 GitHub token 的哈希，内容用由 token 派生的密钥加密（AES-256-GCM）；2 小时没有实例重写过的条目会被删除（使用中的条目会在刷新时被重写）。缩图结果也在这里共享（见「缩图」）。应放在 tmpfs 上，只让 comet 的用户可读 |
| `COMET_CAPTURE_PER_HOUR` | `2` | 每类失败（上游模型、状态码、数字抹掉后的错误信息）每小时最多存几份 |
| `COMET_CAPTURE_MAX_FILES` | `200` | 文件数超过这个就删最旧的 |
| `COMET_CAPTURE_MAX_SIZE` | `256MiB` | 总大小超过这个也删最旧的 |
| **请求处理** | | |
| `COMET_STRIP_PARTS` | `1` | Copilot 不收的内容（音频、文件）换成占位说明；设为 `0` 则返回 400 |
| `COMET_STRIP_STALE_REASONING` | `1` | Responses：遇到过期的 `encrypted_content` 时去掉后重试 |
| `COMET_PIN_ITEM_IDS` | `1` | Responses：让流里的 response id 和各输出项 id 在所有事件（包括结尾快照）里保持一致 |
| `COMET_CONTEXT_ERRORS` | `1` | 按各协议格式改写 Copilot 的超长上下文报错 |
| `COMET_CONTEXT_CHECK` | `0` | 估算超出目录上限时在本地拒绝 |
| `COMET_DOCX_TEXT` | `1` | Word 附件转纯文本（Gemini、chat、messages 三个入口） |
| `COMET_TOOL_RESULT_IMAGES` | `1` | Gemini：工具结果里的 data URL 图片转成图片 part |
| `COMET_IMAGE_SHRINK` | `1` | 缩小 Copilot 会拒收或放不下的图片 |
| `COMET_IMAGE_TRIM` | `1` | 缩完还放不下时，把最早的图片换成文字说明 |
| `COMET_IMAGE_CLEAN` | `1` | 上游返回 400 时，去掉解不开的图片和 JPEG 的 ICC 色彩配置，重发一次 |
| `COMET_IMAGE_MAX_SIDE` | `2048` | 缩图后长边的像素数（256–8000） |
| `COMET_DJPEG` / `COMET_CJPEG` | `djpeg` / `cjpeg` | libjpeg-turbo 的命令行工具（Debian/Ubuntu 装 `libjpeg-turbo-progs`，Homebrew 装 `jpeg-turbo`）。找得到且能用时，缩图的解码和编码交给它们在子进程里做，CPU 约为 Go 解码器的 1/3 到 1/2；找不到，或某张图上失败时，用 Go 缩。设为 `off` 关闭。Windows 和容器镜像里不用 |
| `COMET_CHAT_UPSTREAM_MAX_BODY` | `5MiB` | Copilot `/chat/completions` 的请求体上限（超过返回 413）；Gemini 请求翻译后也走 chat |
| `COMET_VIDEO_FRAMES` | `0` | Gemini：视频转宫格图（需要 ffmpeg） |
| `COMET_FFMPEG`、`COMET_FFPROBE` | `ffmpeg`、`ffprobe` | 两个程序的路径 |
| `COMET_VIDEO_MAX_SHEETS` | `4` | 每段视频最多几张宫格图（每张 16 帧） |
| `COMET_FETCH_URLS` | `0` | Gemini：下载 `fileData` 的 http(s) 链接（只允许公网地址） |
| `COMET_FETCH_MAX_BYTES` | `20MiB` | 单个下载文件的上限 |
| `COMET_SVG_RENDER` | `0` | Gemini：不能作为文本发送的 SVG 图片渲染成 PNG（需要带 librsvg 的 ffmpeg） |
| **联网搜索** | | |
| `COMET_WEB_SEARCH` | `0` | 在 Gemini 入口模拟 googleSearch，并提供 `/v1/alpha/search` |
| `COMET_SEARCH_MODEL` | `gpt-6-luna` | 执行搜索的 Copilot 模型，必须支持 `/responses` |
| `COMET_SEARCH_MAX_ROUNDS` | `2` | 每个请求最多搜几轮；最后一轮会提示模型直接作答 |
| `COMET_SEARCH_TIMEOUT` | `60s` | 单次搜索的超时 |
| `COMET_SEARCH_CONTEXT_SIZE` | `low` | `web_search` 的 `search_context_size`：`low`、`medium` 或 `high` |
| `COMET_SEARCH_REASONING_EFFORT` | `low` | 搜索模型的推理强度 |
| **流续写** | | |
| `COMET_STREAM_CONTINUE` | `0` | Gemini：Copilot 在已经发出正文之后掐断流时，在同一条客户端流里接着写（见下文） |
| `COMET_STREAM_CONTINUE_MODELS` | `gemini-4-carbon,gemini-4-neon,gemini-4-hydrogen` | 对哪些上游模型开启，逗号分隔；`*` 表示全部 |
| `COMET_STREAM_CONTINUE_MAX_AGE` | `25m` | 请求开始超过这么久的流不再续写；`0` 不限 |
| `COMET_STREAM_CONTINUE_MAX_BODY` | `2MiB` | 翻译后的请求体超过这么大的不续写（整条流期间都留着它，计入 `COMET_BODY_BUDGET`） |
| `COMET_STREAM_CONTINUE_BUDGET` | `COMET_BODY_BUDGET` 的 1/4 | 所有流为续写留着的请求体合计上限；会超过它的流不续写 |
| **上游身份**（内置值过时后覆盖） | | |
| `COMET_USER_AGENT` | Copilot CLI 的 UA（`copilot/1.0.123 ...`） | 设置后整个 UA 固定，不再自动更新版本 |
| `COMET_CLIENT_AUTOUPDATE` | `1` | UA 里的版本和 `X-GitHub-Api-Version` 跟随 Copilot CLI 的稳定版（见下文）；`0` 固定用内置值 |
| `COMET_CLIENT_IDENTITY_URL` | `https://raw.githubusercontent.com/comet-proxy/comet/client-identity/client-identity.json` | 发布的、实测过的客户端身份（见下文）；设为空或 `off` 关闭 |
| `COMET_NPM_REGISTRY` | `https://registry.npmjs.org` | 身份文件关掉或连续 7 天取不到时查询 CLI 版本的 registry（镜像） |
| `COMET_INTEGRATION_ID` | `copilot-developer-cli` | 设为其他值时客户端身份不再自动更新（见下文） |
| `COMET_API_VERSION` | `2026-09-21` | `X-GitHub-Api-Version`；设置后固定（UA 仍可跟随） |
| `COMET_EDITOR_VERSION` | `vscode/1.104.1` | token 交换和 `copilot_internal/user` 的 `Editor-Version` |
| `COMET_EDITOR_PLUGIN_VERSION` | `copilot-chat/0.31.2` | 同上，`Editor-Plugin-Version` |
| `COMET_GITHUB_USER_AGENT` | `GitHubCopilotChat/0.31.2` | 同上，`User-Agent` |
| `COMET_GITHUB_API_VERSION` | `2025-05-01` | 同上，`X-GitHub-Api-Version` |
| `COMET_API_BASE` | – | 强制使用指定的 Copilot API 地址，不用各账号自己的 `endpoints.api` |
| `COMET_GITHUB_API` | `https://api.github.com` | token 交换和账号信息 |
| `COMET_UPDATE_CHECK` | `1` | 启动时查询最新版本，有更新的版本就输出 `update available`（见下文）；`0` 关闭 |
| `HTTPS_PROXY`、`GOMEMLIMIT` | | 标准变量（下载 `fileData` 时不走 `HTTPS_PROXY`） |
| **安装脚本 install.sh** | | |
| `COMET_VERSION` | 最新版 | 等同 `--version` |
| `COMET_INSTALL_DIR` | `/usr/local/bin` | 等同 `--dir` |
| `COMET_DOWNLOAD_BASE` | GitHub Releases | 发布文件的镜像地址 |
| `COMET_RAW_BASE` | raw.githubusercontent.com | systemd 单元文件的镜像地址 |
| `COMET_NO_SWAP` | `0` | 等同 `--no-swap`：装完不把正在运行的 `comet@a` / `comet@b` 切到新版本 |

`comet update` 同样读取 `COMET_DOWNLOAD_BASE`。

comet 启动时会在日志里输出当前版本，并在后台到 `COMET_DOWNLOAD_BASE` 查询最新版本（设置了 `HTTPS_PROXY` 时走代理）。有更新的版本时输出一条 `update available`，附带升级命令。这个检查不会延迟启动，也不影响请求处理。这意味着每次启动都会向 github.com（或你的镜像）发一个请求，对方能看到本机 IP，除此之外不发送任何信息。设 `COMET_UPDATE_CHECK=0` 可关闭。

UA 里的 Copilot CLI 版本和 CLI 发送的 `X-GitHub-Api-Version` 在两次 comet 发布之间会过时，所以默认自动跟随。API 版本没有公开的地方可查，所以 comet 仓库里的定时工作流每天从 CLI 的稳定版里把它读出来，对 Copilot 实测这一对值，再发布为 `client-identity.json`（`COMET_CLIENT_IDENTITY_URL`）。启动约 30 秒后和之后每天，comet 取这个文件（设置了 `HTTPS_PROXY` 时走代理）。这个文件说了算：文件合格（版本须是主版本相同、不带前导零的纯 `X.Y.Z`，API 版本须是不在未来的合法 `YYYY-MM-DD` 日期）时直接采用其中的值，比正在用的旧也采用，所以出问题的身份可以回滚，但不会低于内置值。两者一起切换。文件里的 integration id 不是 `copilot-developer-cli` 时，整个文件都不用（需要发布 comet），并记一次警告。文件的 `verified_at` 早于 21 天时照样采用，但记一次 `client identity is stale`（发布的工作流可能停了）。查询失败只记日志，什么都不变。只有文件连续 7 次（每天一次）检查失败时，才退回到 `COMET_NPM_REGISTRY` 上 `@github/copilot` 的 `latest`，只更新 UA 的版本号，而且只前进：这个版本没有经过冒烟测试。身份文件关掉（`COMET_CLIENT_IDENTITY_URL=off`）时以 npm 为准。设置了 `COMET_SHARED_DIR` 时学到的值连同来源存在其中（`client-identity.json`），重启的实例和另一个实例也用它：来自身份文件的值像身份文件本身一样跟随（包括回滚）；来自 npm 的版本只有自己也会去问 npm 的实例（身份文件关掉，或连续 7 次检查失败）才采用，只前进，也不会在共享文件里替换身份文件的值。变化时输出 `client version` 和 `api version`；`/stats` 显示 UA、API 版本及各自的来源（`default`、`env`、`identity`、`auto`（npm）或 `shared`）。`COMET_USER_AGENT` 固定 UA，`COMET_API_VERSION` 固定 API 版本，两者互不影响；`COMET_CLIENT_AUTOUPDATE=0` 两者都用内置值，也不发任何检查请求，自定义的 `COMET_INTEGRATION_ID` 也一样（发布的身份是用默认 id 测过的 CLI 身份）。GitHub 一侧的身份不会自动更新。

## 可选功能

每项功能都有独立开关。默认开启的标准是：行为确定、不依赖 comet 二进制之外的任何东西、能修好原本会失败的请求。达不到这个标准的默认关闭。

| 功能 | 开关 | 默认 | 理由 |
|---|---|---|---|
| 超长上下文报错改写 | `COMET_CONTEXT_ERRORS` | **开** | Copilot 对超长提示词返回 `model_max_prompt_tokens_exceeded`，客户端都不认识。comet 把它改写成各协议自己的报错，客户端就会自动压缩历史：OpenAI/Codex 用 `context_length_exceeded`，Anthropic/Claude Code 用 `prompt is too long: N tokens > M maximum`，Gemini 用 `The input token count (N) exceeds …`。只改写报错，没有风险。 |
| Word 转文本 | `COMET_DOCX_TEXT` | **开** | `.docx` 附件转成一段文本，保留段落、表格和换行，上限 1 MiB。覆盖的位置：Gemini 的 `inlineData` 和下载来的 `fileData`、chat 里带 data URL 的 `{"type":"file"}`、Anthropic 里 base64 来源的 `{"type":"document"}`。不开的话 Copilot 收不了这个文件：`/v1/messages` 直接返回 400（`media_type must be application/pdf`），chat 里只剩一段占位说明。纯 Go 实现，有 zip 炸弹防护。正文部件按包里的关系文件查找，正文不在 `word/document.xml` 的文件也能读。读不出来的文件换成一句说明，请求照常发出；日志只记文件大小和文件头（比如 `D0CF11E0` 是旧版 `.doc` 或加密文件），不记内容。PDF 等其他类型原样不动。 |
| 提前提交 | `COMET_STREAM_EARLY_COMMIT` | **开**（20 秒） | 推理模型思考时，Copilot 可能迟迟不回响应头（实测 gpt-5.4-nano 开高推理要 30 秒）。comet 前面如果有 Cloudflare 这类代理，约 100 秒收不到字节就会断开连接。所以流式请求等上游响应头超过 20 秒，comet 就先发 200 和事件流的响应头，然后定期发保活。这时回答还一个字没发，重试照常进行。如果最后还是失败，错误没法再用 HTTP 状态码返回，就改成各协议自己的流内错误：chat 用 `data: {"error":…}`，messages 用 `event: error`，Responses 用 `response.failed`，Gemini 用错误对象。类型和错误码都保留，超长报错照样能被客户端识别。20 秒内回了响应头的请求不受影响。 |
| 工具结果里的图片 | `COMET_TOOL_RESULT_IMAGES` | **开** | Codex 的 view_image 这类工具，会把截图写成 Gemini `functionResponse` 里的 `"data:image/png;base64,..."` 字符串。作为文本，一张 3 MB 的截图约算 200 万 token，模型看到的也只是一串 base64。comet 把每个 data URL 挪成真正的图片 part，原位置留一句 `[image N attached]`；嵌在序列化 JSON 字符串里的 data URL 也会处理。 |
| 缩图 | `COMET_IMAGE_SHRINK` | **开** | Copilot 的 `/chat/completions` 请求体超过 5 MiB 就返回 413，几张截图就能到；Gemini 请求翻译后走 chat，受同样的限制。Claude 模型还会拒收超过 10 MiB 或某一边超过 8000 px 的图，messages 和 chat 入口都一样。只有这些情况下，comet 才把内联的 PNG、JPEG、GIF 缩到长边 `COMET_IMAGE_MAX_SIDE` 并转成 JPEG（透明处铺白底）；放得下的请求一个字节都不改。为了请求体上限而缩图时，200 KB 以下的图不动，缩完更小才替换。结果是确定的，并按内容哈希缓存，同一段历史每轮得到同样的字节，提示词缓存的前缀不会被打乱。设置了 `COMET_SHARED_DIR` 时各实例共享缩图结果（`img/`，1 小时没用就删，最多 64 MiB：在 tmpfs 上，这些文件计入写入它的实例的内存上限），文件名是图片的哈希，内容用由图片派生的密钥加密。 |
| 裁旧图 | `COMET_IMAGE_TRIM` | **开** | 缩完 chat 请求体仍然超限时，从对话里最早的图片开始换成一句文字说明，每次按 5 张一批裁，会话变长时被裁的集合很少变化。system 提示词里的图不动。不开的话，从这一轮起每一轮都会 413。 |
| 坏图清洗 | `COMET_IMAGE_CLEAN` | **开** | 所有入口遇到解不开的图片（截断的 PNG、损坏的数据）都返回 400，而这张图会一直留在历史里，之后每一轮都失败。上游对带图的请求返回 400 时，comet 把图片逐张解码，解不开的换成文字说明，JPEG 去掉 ICC 色彩配置，然后重发一次。平时没有任何开销；如果没有需要清洗的图，原样返回这个 400。 |
| 本地超限预检 | `COMET_CONTEXT_CHECK` | 关 | 按估算 token 数和模型目录里的 `max_prompt_tokens` 在本地拒绝。Copilot 自己 1 秒内就会拒绝真正超限的请求；估算本来不精确；目录里的上限也不是每个模型都严格执行（实测 Claude 接受了 18 万 token，而目录写的是 12.8 万）。收益小，还可能误拒正常请求。 |
| 视频抽帧 | `COMET_VIDEO_FRAMES` | 关 | Gemini 入口的 `video/*` 均匀抽帧，每 16 帧拼成一张 4x4 宫格 JPEG，最多 `COMET_VIDEO_MAX_SHEETS` 张，并附说明告诉模型没有音轨。需要宿主机装 ffmpeg 和 ffprobe，比较耗 CPU。播放列表和 concat 脚本一律拒绝，ffmpeg 只允许读本地文件。 |
| SVG 图片 | 始终 / `COMET_SVG_RENDER` | 文本开 / 渲染关 | Copilot 只收位图，所以 Gemini 入口的 `image/svg+xml`（内联、工具结果里、下载的）不会作为图片发出。小 SVG（不超过 32 KiB、UTF-8、不含内嵌位图、不是以路径数据为主）直接以源码作为文本发送，模型读得懂。开启 `COMET_SVG_RENDER` 后，其余 SVG 用 ffmpeg 的 librsvg 渲染成白底 PNG，长边 1024 px，宽高比取自 `viewBox`（或绝对单位的 `width`/`height`）。每次渲染限制 1.2 GB 地址空间、10 秒超时，最多同时 2 个，每个请求合计 15 秒，滤镜链或超大内嵌图片会很快失败而不是吃掉几 GB 内存；外部引用（文件、URL）不会加载。两条路都走不了的 SVG 按不支持的内容处理（开启 `COMET_STRIP_PARTS` 时换成说明）。 |
| 下载 `fileData` 链接 | `COMET_FETCH_URLS` | 关 | 下载 http(s) 链接的 `fileData`，按内联数据处理：图片、视频（配合抽帧）、docx、文本和 JSON。这会让 comet 去访问客户端指定的地址，所以要手动开启。内网、回环、链路本地和 CGNAT 地址在建立连接时拦截，重定向和 DNS 重绑定也在拦截范围内。限额：单个文件 `COMET_FETCH_MAX_BYTES`，每个请求最多 10 个文件、合计 64 MiB。链接的查询串不会写进日志，也不会出现在发给模型的说明里。 |
| 联网搜索 | `COMET_WEB_SEARCH` | 关 | 每次搜索都是一次额外的 Copilot 请求，消耗额度和时间。 |
| 流续写 | `COMET_STREAM_CONTINUE` | 关 | 见下文。符合条件的请求体整条流期间都要留着，每次续写是一次额外的 Copilot 请求。 |
| 失败请求抽样 | `COMET_CAPTURE_DIR` | 关 | 文件里是完整的提示词，可能涉及隐私，要不要落盘应由你决定。请求头（API key、token）和 URL 查询串从不保存。按失败类型限频，客户端反复重试同一个坏请求也只会留下几份；目录按文件数和总大小封顶。只在失败路径上工作，由后台协程写盘，队列满了就丢弃这份样本。Gemini 请求存的是翻译后的 chat 请求，也就是 Copilot 实际拒绝的那份。multipart 的图片编辑请求不存（文件是 JSON）。 |

### 联网搜索
- Copilot 没有 googleSearch 工具。开启后，Gemini 请求里的 googleSearch 会换成一个 `web_search(query)` 函数。
- 模型调用这个函数时，comet 用 `COMET_SEARCH_MODEL`（默认 gpt-6-luna）通过 Copilot 自己的 Responses `web_search` 去搜，把结果接进对话后再问一次模型，最多 `COMET_SEARCH_MAX_ROUNDS` 轮。
- 客户端只看到一次完整的回答：每一轮的正文都在，隐藏的函数调用不会出现；结尾附带 `groundingMetadata`，列出搜索词和来源。
- 流式输出照常实时推送，搜索期间发保活。
- 用量是各轮之和，搜索模型消耗的 token 计入 `promptTokenCount`。
- Codex 的 `POST /v1/alpha/search` 也用同样的方式搜索。
- 如果客户端自己声明了名为 `web_search` 的函数，comet 注入的那个改名为 `comet_web_search`。

### 流续写

Copilot 会把很长的 Gemini 流掐掉（HTTP/2 `RST_STREAM CANCEL`），到它的连接偶尔也会在流中间断开。在一个生产部署上实测（2026-12-15）：掐断发生在请求开始后约 10 分 31 秒，全都在这个时刻前后几十毫秒以内，文档里没有写。这时客户端已经收了约 10 分钟、约 1.4 万 token 的回答，剩下的部分换成了一个错误。开启 `COMET_STREAM_CONTINUE=1` 后，comet 把请求再发一次，末尾加一条 assistant 消息放已经发出的正文（prefill），把模型接着写的内容接进同一条流：客户端看到的是一个没有断过的回答。

- **实测**（同样的算法在该部署上，第一个小时）：所有已经有正文的断流都接上了，没有失败的。续写在断流后 6～26 秒开始输出（最长 57 秒），客户端只多等几秒，不用再重试十分钟。
- **成本**：不续写时客户端只能整个重来：第一次的提示词（该样本平均约 8.7 万 token）和已经生成的约 1.4 万输出 token 白费了，重新生成约 1.9 万 token 又要十分钟左右，重试很可能再被掐。续写只生成剩下的部分（约 5 千 token），额外的开销是每次续写把提示词加上已发出的正文再作为输入发一次。
- **计费**：客户付的和一次没断的请求一样：被掐断的那段没有用量，续写报的用量按估算改写（prompt 减去 prefill 的偏高估算，cached 不超过它；candidates 是续写前已发出正文的偏低估算加上续写自己的）。续写的 `maxOutputTokens` 减去已发出内容的偏低估算，但不低于 1024，所以整个回答可能比客户端的 `maxOutputTokens` 略长。
- **函数调用**：已经发出完整函数调用之后断了的流（被 Copilot 掐断，或者调用之后 `COMET_STREAM_IDLE_TIMEOUT` 内没有数据），现在按正常结束的一轮收尾（`finishReason` 为 `STOP`），不再是错误。还没完整的调用丢掉。
- **接缝**：prefill 停在最后一个词的边界上，模型要把这个词剩下的部分重写一遍，comet 核对后丢掉。模型换了说法时（该样本里 18 次中约 7 次），再发一次续写，把整段正文作为 prefill，这些全都把回答写完了。续写从头又答了一遍、或者什么都没添就结束的不用，客户端收到原来的错误。
- **为什么放在 comet**：不多一跳、不加延迟，所有 comet 的客户端都受益。

续写里的思考内容不转发；`responseId`、`modelVersion` 保持第一条流的。不续写的情况：结构化输出（`responseMimeType` 为 JSON）、联网搜索请求、非流式请求、不在 `COMET_STREAM_CONTINUE_MODELS` 里的模型（默认列的是实测过 prefill 续写的模型）、超过 `COMET_STREAM_CONTINUE_MAX_AGE` 的流、客户端已经走了，每个请求超过 2 次断流，以及会超过 `COMET_STREAM_CONTINUE_BUDGET` 的请求体。comet 关停排空期间不再发起新的续写；续写过的流比一次请求活得久，要让它们写完，`COMET_DRAIN_TIMEOUT` 应覆盖 `COMET_STREAM_CONTINUE_MAX_AGE`。续写请求是 agent 轮次（`X-Initiator: agent`）。chat 和 messages 的流不续写：没有证据表明 Copilot 会掐它们，也没验证过 prefill 在那里管用。访问日志里有 `cont`（发生了什么，比如 `joined_overlap`、`mismatch,joined_exact`、`fn_call_end`、`restart`、`empty`、`limit`、`model`、`budget`），`/stats` 的 `stream_continue` 按同样的事件计数（每发一个续写请求记一次 `sent`）。

## 监控

`GET /stats`（JSON）和 `GET /metrics`（Prometheus 文本格式 0.0.4）都不需要 token，也不含任何账号的数据。两者给的是同一批数：运行时的数取自同一份采样，采样不停世界，保留 1 秒，所以频繁轮询哪个都很便宜，两边也对得上。含义与 Prometheus 标准 Go 和 process 采集器的某个指标完全相同的，用那个指标的名字，现成的仪表盘可以直接用；其余的以 `comet_` 开头。“没有上限”（`/stats` 里的 `-1`）在 `/metrics` 里是 `+Inf`。没有延迟直方图：访问日志里有 `ttfb_ms` 和 `dur_ms`。

| 指标 | 类型 | `/stats` | 含义 |
|---|---|---|---|
| `comet_requests_total{endpoint,status}` | counter | `requests` | 已回复的请求 |
| `comet_upstream_attempts_total{result}` | counter | `attempts` | 发往上游的请求 |
| `comet_retries_total` | counter | `retries` | 同一账号上第一次之后的重试 |
| `comet_token_refresh_total{result}` | counter | `token_refresh` | Copilot token 的换取 |
| `comet_stream_cuts_total{endpoint,reason}` | counter | `stream_cuts` | 没有以最后一个事件结束的流 |
| `comet_stream_continue_total{endpoint,event}` | counter | `stream_continue` | 流续写的事件 |
| `comet_stream_bytes_total` | counter | `stream_bytes` | 转发的流式字节数 |
| `comet_feature_total{event}` | counter | `features` | 可选功能的计数 |
| `comet_inflight`、`comet_accounts`、`comet_body_budget_bytes` | gauge | `inflight`、`accounts`、`body_budget_use` | 在途请求；缓存的客户端账号数；占用的请求体字节 |
| `comet_tool_schema_cache_{hits,misses,evictions}_total` | counter | `tool_schema_cache` | Gemini 工具 schema 缓存 |
| `comet_tool_schema_cache_entries`、`comet_tool_schema_cache_bytes` | gauge | `tool_schema_cache` | 缓存的大小 |
| `comet_build_info{version}` | gauge（1） | `version` | |
| `comet_client_info{user_agent,version,source,api_version,api_source,auto_update}` | gauge（1） | `client` | 正在用的 Copilot CLI 身份 |
| `go_info{version}` | gauge（1） | `runtime.go_version` | |
| `go_goroutines`、`go_sched_gomaxprocs_threads` | gauge | `runtime.goroutines`、`gomaxprocs` | |
| `go_gc_gogc_percent`、`go_gc_gomemlimit_bytes` | gauge | `gogc_percent`、`gomemlimit_bytes` | `+Inf`：GC 关闭、没有限制 |
| `go_memstats_heap_alloc_bytes`、`_heap_inuse_bytes`、`_heap_objects`、`_next_gc_bytes`、`_sys_bytes` | gauge | `heap_objects_bytes`（`heap_alloc`）、`heap_inuse_bytes`、`heap_objects`、`heap_goal_bytes`、`memory_total_bytes`（`sys`） | |
| `go_memstats_alloc_bytes_total`、`go_memstats_mallocs_total` | counter | `alloc_bytes_total`、`alloc_objects_total` | |
| `go_gc_heap_live_bytes` | gauge | `heap_live_bytes` | |
| `go_gc_duration_seconds` | summary | `gc_pause_seconds`、`gc_cycles` | 启动以来单次 GC 暂停的 0.5、0.9、0.99、1 分位；`_count` 是 GC 轮数，`_sum` 是暂停的总时长，由运行时的直方图估算 |
| `go_memstats_gc_cpu_fraction`、`comet_gc_cpu_busy_ratio` | gauge | `gc_cpu_fraction`、`gc_cpu_fraction_busy` | GC 占可用 CPU 时间的比例；占实际用掉的 CPU 时间的比例 |
| `process_start_time_seconds` | gauge | `uptime_seconds` | |
| `process_open_fds`、`process_max_fds` | gauge | `open_fds`、`fd_limit` | 只在 Linux 上有；数不出打开的描述符时不输出 `process_open_fds` |

`/metrics` 里没有的：`alloc_bytes_per_second` 和 `alloc_rate_seconds`（用 `rate(go_memstats_alloc_bytes_total[…])`）、`sample_age_seconds`，以及顶层的 `goroutines`（轮询时现读；`go_goroutines` 是采样里的那个）。
