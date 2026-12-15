# 更新日志

[English](CHANGELOG.md) · [README](README.zh-CN.md)

comet 的主要变更都记在这里，新版本在前。格式参照
[Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)。

## [Unreleased]

## [0.11.0] - 2026-12-15

不需要改任何配置。断流续写默认关闭，设 `COMET_STREAM_CONTINUE=1` 才打开；网关错误重试始终生效。

### 新增

- `COMET_STREAM_CONTINUE`（默认关）：Copilot 在已经发出正文之后掐断 Gemini 流时（约 10.5 分钟处的
  `RST_STREAM`，或连接断开），comet 让模型从已发出的正文接着写，接进同一条流，按一次没断的请求计费。
  已经发出完整函数调用之后断了的流按正常结束的一轮收尾。对 `COMET_STREAM_CONTINUE_MODELS` 开启（默认是
  实测过的 Gemini 模型），请求体不超过 `COMET_STREAM_CONTINUE_MAX_BODY`（2 MiB），合计不超过
  `COMET_STREAM_CONTINUE_BUDGET`；访问日志的 `cont=`、`/stats` 的 `stream_continue`、`/metrics` 的
  `comet_stream_continue_total`。见 [docs/configuration.zh-CN.md](docs/configuration.zh-CN.md#流续写)。

### 修复

- Copilot API 前面的 GitHub 前端出错时，Copilot 回 502、503 或 504，响应体是 GitHub 的
  HTML 错误页或一行文字。现在 comet 会稍等片刻（有上游的 `Retry-After` 就按它等，最多
  2 秒，否则 300-600 毫秒）把这样的请求再发一次（计入
  `comet_upstream_attempts_total{result="gateway_retry"}`），再失败就回同样的状态码，
  带上上游的 `Retry-After` 和请求 id，正文按入口协议的错误格式换成一句固定说明（Gemini：
  504 为 `DEADLINE_EXCEEDED`，502、503 为 `UNAVAILABLE`），不再把整页 HTML 交给客户端。
  页面开头仍记在访问日志里，GitHub 的请求 id 记为 `gh_req`。Copilot 自己的 JSON 错误
  原样转发，不重试。不重试的情况：图片请求、客户端已经断开、这次失败用了 20 秒以上、等响应头
  已经用掉一半时限。Gemini `googleSearch` 背后的联网搜索请求和之后的后续请求同样处理，
  后续请求最终失败时回网关的状态码，不再是 502。`COMET_STREAM_CONTINUE` 的每个续写请求也是
  这样，之后才轮到续写自己的等待和下一次尝试。

- `/v1/images/edits`：comet 只在 mime/multipart 读到同一个 `model` 字段时才读出它。第一个分隔行前以单独
  LF 结尾的前导行现在按 mime/multipart 的方式读，头部行里有单独 LF 的请求体不再读，第一个分隔行必须在前
  4 KiB 内开始；否则畸形请求体可能被读出一个 mime/multipart 读不到的模型。

## [0.10.0] - 2026-12-14

不需要改配置。一个 token 不再限制最多 128 个请求在途；自己设过 `COMET_ACCOUNT_CONCURRENCY` 的，仍按设的值。

### 新增

- 发往 Copilot 的请求分摊到 `COMET_UPSTREAM_CONNS`（默认 4）条 HTTP/2 连接上，不再都走
  一条。以前一条连接断了，上面的请求会一起失败。设为 `1` 恢复原来的行为。

### 变更

- `COMET_ACCOUNT_CONCURRENCY` 默认改为 `0`（不限制），0.9.0 里是 128。前面是网关、所有人的
  请求共用一个 token 时，这个上限会给正常流量回 429。要防止一个客户端占满
  `COMET_MAX_CONCURRENCY` 的名额时再设。
- 还没收到响应头、到 Copilot 的连接就断了的请求，现在会重发一次，不再直接回 502。这时
  客户端还没收到任何回答。如果 Copilot 已经处理过第一份，可能计两次，和客户端收到 502
  后自己重试一样。图片请求不重发。次数见
  `comet_upstream_attempts_total{result="conn_broke"}`。

## [0.9.0] - 2026-12-11

不需要改配置。一个客户端 token 现在最多同时有 128 个请求在途（`COMET_ACCOUNT_CONCURRENCY`，设为 `0` 恢复原来的行为）；comet 解析不了的配置值现在会报出来，不再被当作"关"（见"变更"）。

### 新增

- `/metrics` 与 `/stats` 的内容一致：运行时一节（goroutine、堆、分配、GC 暂停与 CPU
  占比、GOMAXPROCS、GOMEMLIMIT、GOGC、打开的文件描述符及其上限）、重试次数、Gemini
  工具 schema 缓存、版本（`comet_build_info`）和正在使用的 Copilot CLI 身份
  （`comet_client_info`）。含义与 Prometheus 标准 Go、process 采集器相同的数字沿用标准名
  （`go_goroutines`、`go_memstats_*`、`go_gc_duration_seconds`、`process_open_fds` 等），
  现成的面板可以直接用；"没有上限"是 `+Inf`。抓取不停世界。指标清单见
  docs/configuration.zh-CN.md。

### 变更

- 一个账号（一个客户端 token）最多同时有 `COMET_ACCOUNT_CONCURRENCY`（默认 128）个请求
  在途，一个客户端不再能占满 `COMET_MAX_CONCURRENCY` 的全部名额、让其他人都拿到 503。
  超出的请求得到 429 和 `Retry-After: 1`，形状是各协议表示限流的那一种（OpenAI
  `rate_limit_exceeded`、Anthropic `rate_limit_error`、Gemini `RESOURCE_EXHAUSTED`），
  不占全局名额。被拒的请求计入 `account_conc_refused`，访问日志里是 `tries=0
  err="account concurrency limit"`。设为 `0` 关闭；每个实例各数各的。请求体预算仍由所有
  账号共用。
- 开关设成 comet 不认识的值（`COMET_IMAGE_SHRINK=ture`）不再把功能关掉：和写错的数字、
  时长、大小一样，记一条 `config warning` 并用默认值。开关认 `1`/`true`/`yes`/`on` 和
  `0`/`false`/`no`/`off`，不分大小写。
- 启动时，comet 不认识的每个 `COMET_*` 变量告警一次：笔误（`COMET_KEEPALIVES`，并提示
  最接近的已知名字），或 0.7.0 之前的版本才读的变量。告警不会让 comet 停下；
  `COMET_LOG=off` 时也会记，设了 `COMET_LOG_FILE` 时同时写到 stderr，所以 journal 里
  看得到。
- `/metrics` 的每个指标族都有 `# HELP` 行，序列的顺序固定，标签值按文本格式转义。已有的
  指标名和标签不变。
- GitHub release 的正文取自 `CHANGELOG.md` 里该版本的小节；打标签的提交通过全部检查之后
  才发布。

### 修复

- comet 连不上 Copilot 或 GitHub 时，发给客户端的错误里可能带有本机的 IP 和端口、上游
  的地址或 `HTTPS_PROXY` 的地址。现在客户端拿到的是固定的措辞，比如 "could not connect
  to Copilot"、"timed out waiting for Copilot's response headers"、"GitHub answered
  HTTP 503 to /copilot_internal/user: ..."；完整的错误仍在访问日志里。
  `GET /copilot_internal/user`（它的失败现在也记日志）、联网搜索、Gemini 流，以及
  `fileData` URL 或视频用不了时留下的提示同样处理。
- 有请求在途的账号可能在请求读入或处理请求体时被移出账号缓存（超过 1024 个 token，或
  空闲清扫），这个 token 的下一个请求于是用上了第二个账号。

## [0.8.1] - 2026-12-10

不需要改配置。从源码安装改用 `cmd/comet` 路径（见"变更"）；发布的二进制和 `install.sh` 不受影响。

### 新增

- `/stats` 增加 `runtime` 一节：goroutine 数、堆、累计分配与分配速率、GC 轮数、暂停分位数与
  GC 占用的 CPU 比例、生效中的 GOMAXPROCS、GOMEMLIMIT 与 GOGC、运行时长，以及（Linux 上）
  打开的文件描述符数。

### 变更

- `/stats` 不再在每次轮询时停世界：数字改从 `runtime/metrics` 读，一份采样供之后一秒内的
  轮询使用。`heap_alloc` 和 `sys` 含义不变，取自同一份采样。
- Gemini 入口按 `tools` 的字节缓存它的翻译结果，agent 每轮都带的同一套工具只翻译一次：200 个
  声明（315 KB）原来每个请求 23 ms、分配 5.8 MB，命中时只要 0.9 ms、0.4 MB。每个请求的上限不变。
  缓存最多 32 MiB，`/stats` 的 `tool_schema_cache` 显示命中情况。
- Go 源码从仓库根目录移到 `cmd/comet/`，根目录只留文档、部署文件和脚本。从源码安装改用
  `go install github.com/comet-proxy/comet/cmd/comet@latest`。从下一个版本起，原来的根路径
  `github.com/comet-proxy/comet@latest` 不再能构建出 comet。

### 修复

- 上游提前结束的 chat、Responses、Messages 流（关闭、重置、空闲超时，或者什么都没发）到了
  客户端是正常的结尾，很多 SDK 会当成完整或空的回答。现在以该协议的错误事件结束，一个字节
  都还没发时回 HTTP 502 / 504；正常结束的流原样透传。这类流记在日志里（`cut=`），`/stats`
  里有计数（`stream_cuts`）。
- 不带 `alt=sse` 的 Gemini `streamGenerateContent` 请求，联网搜索某一轮拿到读不懂的回答时以
  `]]` 结尾，不是合法的 JSON。

## [0.8.0] - 2026-12-09

不需要改配置；默认值的变化列在"变更"里。

### 新增

- 图片接口 `/v1/images/generations` 和 `/v1/images/edits`（multipart），供 `gpt-image-*`
  使用，响应格式与 OpenAI 一致。`stream: true` 返回 400，与 Copilot 相同；不提供
  `/v1/images/variations`（404）。
- 模型在 Copilot 上只能走别的接口时（在 chat 上用图片模型、在 chat 上用只支持 responses
  的模型），返回明确的 400，并写明它可用的接口。
- Copilot 客户端身份（`User-Agent`、`Copilot-Integration-Id: copilot-developer-cli`、
  `X-GitHub-Api-Version`）自动跟随 Copilot CLI。本仓库每天有个工作流从 npm 取最新 CLI 的
  这些值，对真实 Copilot 冒烟测试后发布到 `client-identity` 分支；comet 每天读一次，连续一周
  读不到就改为跟随 npm 上最新的 CLI 版本号，且永远不低于内置值（CLI 1.0.123，API
  `2026-09-21`）。默认开启：`COMET_CLIENT_AUTOUPDATE=0` 关闭，`COMET_USER_AGENT` /
  `COMET_API_VERSION` 固定某个值，自定义 `COMET_INTEGRATION_ID` 也会关闭。`/stats` 的
  `client` 一项显示当前身份。
- 发给 GitHub 的身份可以用 `COMET_EDITOR_VERSION`、`COMET_EDITOR_PLUGIN_VERSION`、
  `COMET_GITHUB_USER_AGENT`、`COMET_GITHUB_API_VERSION` 设置。

### 变更

- 每个请求都更快、内存更省：一个 5 MB 请求在处理流程里约 5–7 ms，原来 8–17 ms（Gemini 约
  20 ms，原来 49 ms）。请求体只读一遍，查已缓存的 token 不加锁，读 JPEG 尺寸不解码，
  `/responses` 流式每个事件不分配内存，.docx 转换结果会缓存。
- `COMET_HEADER_TIMEOUT` 默认改为 10 分钟（原为 5 分钟）：高负载时 Copilot 有时会把 Gemini
  推理请求的响应头压住超过 5 分钟。
- 保活从客户端最后收到数据的时间算起，空闲超时从上游最后发送数据的时间算起。
- 对未验证 token 的 GitHub 调用最多同时 4 个；其余未验证 token 的请求最多等 5 秒，然后返回
  503 和 `Retry-After: 5`。已验证的 token 不受影响。账号缓存满时优先淘汰未验证的 token。
- `/copilot_internal/user` 返回 200 即视为 token 已验证；同一个新 token 的并发调用逐个发给 GitHub。
- count_tokens 接口：请求体过大返回 413，请求体预算已满返回 503。
- 网络搜索的每一轮计入请求体预算（503；流已开始时发错误事件）。`/v1/alpha/search` 受并发
  上限和请求体预算约束，并计入统计。
- 两个实例共用 `COMET_SHARED_DIR` 时，共享目录锁最多等 2 秒。
- 模型改名直接在原处写入（新名字较短时用空格补齐）；模型目录里 id 重复时以第一行为准。
- Docker 镜像改用当前的 Go 版本（`golang:alpine`）构建。

### 修复

- HTTP/2 会把每个请求体连同它在 `COMET_BODY_BUDGET` 中的份额一直占到回答结束，高负载时新
  请求拿到 503。现在请求体发完就释放（#4）。
- 带网络搜索且图片被缩小的 Gemini 请求可能 panic，或把搜索结果放错位置。
- 被 GitHub 拒绝的 token，在刷新模型目录遇到 GitHub 5xx 后又被当成已验证。
- 两个实例同时清理共享图片缓存时，删掉的文件最多是上限要求的两倍。
- Gemini：一个精心构造的小请求就能让转换占用几百 MiB 内存或数秒 CPU。超过新上限（内容和
  part 共 50,000 个，工具和 schema 值共 100,000 个，外加 schema 清理的工作量预算）的请求
  返回 400 `INVALID_ARGUMENT` 并写明是哪个上限；正常请求不受影响。

## [0.7.9] - 2026-12-08

### 变更

- 图片、不支持的内容块和附件这几项检查合成对请求体的一遍扫描，不再做十一次子串查找：一个
  5 MB 的 chat 请求原来花约 36 ms，现在 2–4 ms。行为不变（#2）。

## [0.7.8] - 2026-12-07

### 新增

- 每个响应都带 `X-Comet-Version` 头，每个 Gemini 响应对象都带 `cometVersion` 字段；网关丢掉
  响应头时，客户端也能知道是哪个 comet 版本回答的（#1）。

### 变更

- Gemini 流式响应里，每个工具调用的参数一完整就发出，不再把所有并行调用压到最后；较长的
  并行调用轮次不再触发 comet 前面网关的空闲超时（#1）。

## [0.7.7] - 2026-12-06

### 修复

- Gemini：工具 `functionResponse.parts` 里的 Word、文本或 JSON 文件被转换后又被丢掉。现在它
  像图片一样跟在工具结果后面，标注为 `[file from tool <name>]`。

## [0.7.6] - 2026-12-06

### 新增

- 装有 `djpeg` / `cjpeg`（libjpeg-turbo）并通过自检时，缩图在子进程里用它们做，CPU 只需原来的
  三分之一到一半。`COMET_DJPEG` / `COMET_CJPEG` 可指定路径或设为 `off`；没有时用纯 Go。
- 缩好的图通过 `COMET_SHARED_DIR/img` 在实例间共享，用由图片派生的密钥加密（最多 64 MiB /
  2048 个文件）。新统计项：`image_cache_hits`、`image_cache_shared_hits`、
  `image_shrinks_computed`、`image_tool_shrinks`、`image_tool_fallbacks`。

### 修复

- Word：按 Word 自己的顺序找主文档部分（包关系、`word/document.xml`、内容类型），主部分不叫
  `word/document.xml` 的文件也能转换。读不了的文件会在日志里记下大小和文件签名（不记内容），
  错误文字固定且有长度上限。
- 扫描段超过 100 个的 JPEG 原样保留，不再花几分钟去解码。
- 比画布小的 GIF 帧缩图时被拉伸。

## [0.7.5] - 2026-12-04

### 新增

- 启动后在后台检查有没有更新的版本，有就记一行 `update available`，附上 `sudo comet update`
  命令。不会拖慢任何事；`dev` 构建跳过，`COMET_UPDATE_CHECK=0` 关闭。使用
  `COMET_DOWNLOAD_BASE` 和 `HTTPS_PROXY`。

### 变更

- `comet update` 支持更多镜像：从 `/latest` 跳转里读版本号，镜像拒绝 HEAD 时改用 GET。
- `deploy/comet.env.example` 列出了 `COMET_SVG_RENDER` 和 `COMET_UPDATE_CHECK`。

### 修复

- 开启 `COMET_SVG_RENDER=1` 时，核数多（约 32 核以上）的机器上渲染可能失败；现在单线程渲染。

### 升级说明

- `sudo comet update` 即可，单元文件不用改。

## [0.7.4] - 2026-12-04

### 新增

- Gemini 入口：SVG 图片不再作为图片发给 Copilot（它会拒绝）。较小的结构化 SVG（不超过
  32 KiB）以文本发送；其余的换成一条说明（`COMET_STRIP_PARTS=0` 时返回 400）。
- *（可选）* `COMET_SVG_RENDER=1` 用 ffmpeg 的 librsvg 解码器（`COMET_FFMPEG`）把其余 SVG
  渲染成 PNG，不加载外部资源，内存、时间和并发都有限制。新统计项：`svg_rendered`、`svg_failed`。

### 修复

- 视频缩略图拼图一律编码为全范围 4:2:0 JPEG；ffmpeg 8 拒绝有限范围的输入，某些视频会整个失败。
  ffmpeg 失败时会写明源视频的像素格式和范围。

### 升级说明

- `sudo comet update` 即可，单元文件不用改。SVG 渲染默认关闭。

## [0.7.3] - 2026-12-04

### 新增

- `install.sh --systemd` 安装、启动并设为开机自启两个实例 `comet@a` 和 `comet@b`，共用
  `comet.socket`；正在跑的 `comet.service` 会无缝迁移过去。`--single` 照旧只装一个实例；
  `--swap` 仍接受但不起作用。
- 两个实例互相保活：`WatchdogSec=30s`（comet 只在自检通过时报告存活，卡住的进程会被
  `SIGABRT` 杀掉并重启）和 `StartLimitIntervalSec=0`。
- `COMET_SHARED_DIR`（单元里是 `/run/comet`）让各实例共享每个 token 的 Copilot 凭据和模型
  列表，用由 token 派生的密钥加密。
- `GET /copilot_internal/user` 用客户端的 token 透传到 GitHub。

### 变更

- `comet swap` 在 `comet@a`/`comet@b` 和 `comet@c`/`comet@d` 两组之间轮换，然后停掉其他所有
  实例，包括卡在自动重启里的。
- OAuth token（`gho_`、`ghu_`）先直接当 Bearer 用，和 Copilot CLI 一样；Copilot 回 401 时该账号
  改走 token 交换。

### 升级说明

- 重新运行 `install.sh --systemd` 才能拿到新的单元文件；只运行 `sudo comet update` 会保留旧的。
- 实例状态目录从 `/var/lib/comet/<i>` 改为 `/var/lib/comet-<i>`。以前抽样保存的失败请求留在原处。

## [0.7.2] - 2026-12-04

### 修复

- Claude 模型的 chat completions：Copilot 每个内容块回一个 choice，现在合并成一个（文本拼接、
  包含全部工具调用），流式工具调用的 index 从 0 重新编号。`n > 1` 时不做。
- GitHub CLI 的 token（`gh auth token`）可以用了：token 交换拒绝时，comet 确认账号有 Copilot
  权限后直接用这个 token。

## [0.7.1] - 2026-12-04

### 修复

- Responses 流：按 id 合并最终 `response.completed` 快照的客户端（AI SDK、OpenCode 等）不再
  重复每一项；comet 保持第一个 `response.id` 并固定快照里各项的 id（`COMET_PIN_ITEM_IDS`，默认开）。
- 刚被 GitHub 拒绝的 token 在 `GET /v1/models` 上也返回 401，而不是空列表。

## [0.7.0] - 2026-12-04

### 不兼容变更

- 客户端用自己的 GitHub token（`gho_`、`ghu_` 或 `github_pat_`）作为 API key（`Authorization:
  Bearer`、`x-api-key`、`api-key`；Gemini 路径也可用 `x-goog-api-key` / `?key=`），comet 使用
  这个 token 的 Copilot 订阅。没有 GitHub token 或 GitHub 拒绝该 token 的请求返回 401。
- 不再有 API key 和共享账号池，也就没有账号间的故障切换：Copilot 的 402/429/5xx 直接返回给客户端。
- comet 在公网地址上启动不再要求 key：能连上它的人都能用自己的 token 使用它。

### 移除

- `COMET_API_KEYS`、`COMET_API_KEYS_FILE`、`COMET_NO_AUTH`、`COMET_TOKEN`、
  `COMET_TOKENS_FILE`、`COMET_MAX_TRIES`、`COMET_COOLDOWN_402`、`COMET_RELOAD_INTERVAL`、
  `COMET_GITHUB_WEB`（现在会被忽略）；`-tokens` / `-keys` 参数；`comet login` / `comet check`
  子命令。不再读取 tokens 文件。
- `/stats` 和 `/metrics` 不再需要 key，也不含按账号的数据；`comet_accounts` 改为普通 gauge。

### 升级说明

- 给每个客户端配一个 GitHub token，替换原来的 `sk-...` key。
- 只对信任的客户端开放 comet，或在前面放一个做鉴权的代理。
- 装过 systemd 单元的，要更新单元（`install.sh --systemd`，或自己删掉 `COMET_TOKENS_FILE` 和
  `LoadCredential=tokens` 两行）。

## [0.6.0] - 2026-12-04

### 新增

- 不中断请求的升级：两个 systemd 实例（`comet@.service`）共用 `comet.socket`。`comet swap`
  用新二进制启动空闲的实例并让旧实例排空；`comet update` 下载发布包、校验 `SHA256SUMS`、替换
  二进制并切换（`-version`、`-no-swap`）。`install.sh --systemd --swap` 负责设置。
- 退出分三步排空（停止接连接、用 `Connection: close` 结束长连接、等在途请求），期间 `/healthz`
  返回 503。新变量 `COMET_DRAIN_IDLE`（默认 `5s`）。
- 访问日志新增 `finish`、`max_out`、`cached_tok`、`reason_tok` 字段；新计数器 `truncated_outputs`。
- *（可选）* `COMET_CAPTURE_DIR` 保存 Copilot 以 4xx 拒绝的请求体，按 `COMET_CAPTURE_PER_HOUR`
  限速，受 `COMET_CAPTURE_MAX_FILES`、`COMET_CAPTURE_MAX_SIZE` 限制；从不保存请求头。
- Gemini：针对 Copilot 的 Gemini 模型拒绝的写法，新增三条 schema 规则（没有 `type` 的
  `properties`、没有 `type` 的 `items`、含 `array`/`object` 的类型联合）。

### 变更

- 单元文件改用 `Type=notify` 和 `NonBlocking=yes`；以前正在排空的实例可能卡在 `accept`，直到
  下一个连接到来。
- Gemini：只有解码出真实图片头的 data URL 才会从工具结果里提出来，工具返回的源码里的 data
  URL 保持为文本。

### 修复

- 调色板之前有超过 4 KiB 元数据的 PNG 逃过了 8000 px 的限制。

### 升级说明

- 自己安装单元文件的，要更新：`comet.service` 现在需要 `Type=notify` 和新的二进制。

## [0.5.0] - 2026-12-03

### 新增

- `COMET_STREAM_EARLY_COMMIT`（默认 `20s`，`0` 关闭）：流式请求等上游响应头超过这个时间，comet
  先回 200 并自己发保活，前面的代理就不会掐断慢的推理流。之后的失败以协议自己的流内错误送达。
  新计数器 `early_commits`。
- Gemini：工具结果里的图片（`COMET_TOOL_RESULT_IMAGES`，默认开）作为真正的图片部分发送，而不是文本。

### 变更

- `COMET_HEADER_TIMEOUT` 默认改为 `5m`（原为 `120s`）。
- Gemini：`mimeType` 为空或 `application/octet-stream` 的 `inlineData` 按内容识别类型，不再丢弃。
- Gemini：五条 schema 清理规则与 Copilot 内部代理一致（`enum` 的类型、数组上的 `enum`、列表
  形式的 `type`、合并的 `anyOf`、元组）。

## [0.4.0] - 2026-12-03

### 新增

- 针对 Copilot 会拒绝的图片，新增三个默认开启的开关（都不会改动本来就能成功的请求）：
  - `COMET_IMAGE_SHRINK`：chat 请求体超过 `COMET_CHAT_UPSTREAM_MAX_BODY`（5 MiB），或图片
    超出 Claude 的限制时，把 PNG、JPEG、GIF 缩到 `COMET_IMAGE_MAX_SIDE`（2048）。
  - `COMET_IMAGE_TRIM`：请求体仍然太大时，把最早的图片换成一条说明。
  - `COMET_IMAGE_CLEAN`：收到 400 后去掉解不开的图片、去掉 JPEG 的 ICC 配置，重发一次。
- 计数器 `images_shrunk`、`images_trimmed`、`images_cleaned`、`image_retries`。

### 变更

- 所有账号的模型目录里都没有的模型，返回各 SDK 格式的 404（`model_not_found`、
  `not_found_error`、Gemini 的 `NOT_FOUND`），而不是 503。

## [0.3.0] - 2026-12-03

### 新增

- `.docx` 附件在所有接口上都会转成文本（chat 的 `file` 部分、Anthropic 的 `document` 块），
  不再只限 Gemini。

### 变更

- 配置说明移到 `docs/configuration.md`（及 `docs/configuration.zh-CN.md`）。

### 修复

- 客户端在流中途停止读取可能让进程崩溃。
- 卡住的分块上传可能占满整个请求体预算；现在读请求体 30 秒没有进展就超时，`fileData` 下载也
  计入预算。
- Gemini：id 被改写过的 `functionResponse` 配错了调用。
- 换 token 的错误不再引用响应体，无效的下载 URL 不再回显查询串。
- SSRF 防护会拦截 NAT64、6to4、IPv4 兼容和站点本地 IPv6 地址。
- `GET /v1/models/{id}` 对 OpenAI 客户端返回 OpenAI 的格式。
- 其他小修复：搜索的 401 处理、搜索的数组回退、schema 清理的速度、非流式响应体的空闲超时、
  账号标签上的数据竞争。

## [0.2.0] - 2026-12-03

### 新增

- 可选功能，各有独立开关：
  - `COMET_CONTEXT_ERRORS`（开）：把 Copilot 的提示过长错误改写成各协议自己的上下文超长错误，
    让客户端去压缩上下文。
  - `COMET_DOCX_TEXT`（开）：Gemini 的 `.docx` inline 数据转成纯文本。
  - `COMET_CONTEXT_CHECK`（关）：按模型目录的上限在本地预检提示长度。
  - `COMET_VIDEO_FRAMES`（关）：用 ffmpeg 把视频转成缩略图拼图。
  - `COMET_FETCH_URLS`（关）：下载 `fileData` 链接（只限公网地址）。
  - `COMET_WEB_SEARCH`（关）：通过 Copilot 的网络搜索模拟 Gemini 的 `googleSearch`；也提供
    Codex 的 `/v1/alpha/search`。
  - `COMET_LOG_FILE`：日志写文件并按大小轮转；`SIGHUP` 重新打开。
- `/stats` 和 `/metrics` 中的功能计数器。

### 变更

- `/responses/compact` 原样转发到上游，不再由 comet 自己回 404。

## [0.1.0] - 2026-12-03

首个版本：一个静态二进制的 GitHub Copilot 反向代理。

### 新增

- 透传 `/v1/chat/completions`、`/v1/responses`、`/v1/messages`、`/v1/embeddings`；
  `/v1/models`；本地估算 `count_tokens`。
- Gemini API（`generateContent`、`streamGenerateContent`、`countTokens`、模型列表）转换到
  Copilot 的 chat 接口，包括工具调用、`thoughtSignature` 往返和 schema 清理。
- 来自 tokens 文件或 `COMET_TOKEN` 的账号池：OAuth token 交换与细粒度 PAT、会话亲和、故障
  切换和按状态码冷却；客户端 API key（`COMET_API_KEYS`）；`comet login`（设备码登录）和
  `comet check`。
- SSE 保活，`/healthz`、`/stats`、`/metrics`，systemd socket 激活单元。
- `install.sh`：下载 linux/darwin amd64/arm64 的发布包，校验 `SHA256SUMS`，加 `--systemd`
  时装好单元。

[Unreleased]: https://github.com/comet-proxy/comet/compare/v0.11.0...HEAD
[0.11.0]: https://github.com/comet-proxy/comet/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/comet-proxy/comet/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/comet-proxy/comet/compare/v0.8.1...v0.9.0
[0.8.1]: https://github.com/comet-proxy/comet/compare/v0.8.0...v0.8.1
[0.8.0]: https://github.com/comet-proxy/comet/compare/v0.7.9...v0.8.0
[0.7.9]: https://github.com/comet-proxy/comet/compare/v0.7.8...v0.7.9
[0.7.8]: https://github.com/comet-proxy/comet/compare/v0.7.7...v0.7.8
[0.7.7]: https://github.com/comet-proxy/comet/compare/v0.7.6...v0.7.7
[0.7.6]: https://github.com/comet-proxy/comet/compare/v0.7.5...v0.7.6
[0.7.5]: https://github.com/comet-proxy/comet/compare/v0.7.4...v0.7.5
[0.7.4]: https://github.com/comet-proxy/comet/compare/v0.7.3...v0.7.4
[0.7.3]: https://github.com/comet-proxy/comet/compare/v0.7.2...v0.7.3
[0.7.2]: https://github.com/comet-proxy/comet/compare/v0.7.1...v0.7.2
[0.7.1]: https://github.com/comet-proxy/comet/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/comet-proxy/comet/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/comet-proxy/comet/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/comet-proxy/comet/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/comet-proxy/comet/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/comet-proxy/comet/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/comet-proxy/comet/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/comet-proxy/comet/releases/tag/v0.1.0
