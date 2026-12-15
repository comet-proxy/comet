# comet

GitHub Copilot 反向代理：用一个静态二进制，把 Copilot 以 OpenAI、Anthropic、Gemini 兼容接口暴露出来。每个客户端带上自己的 GitHub token，comet 就用这个 token 的 Copilot 订阅。

[English](README.md) · [配置文档](docs/configuration.zh-CN.md) · [架构设计](DESIGN.md)

## 特色

- **主流客户端协议都支持**：OpenAI chat、Responses、Anthropic Messages 原样透传；Gemini API（`generateContent`、流式、`countTokens`）由 comet 翻译。gemini-cli 和 google-genai SDK 可以直接用 Copilot 里的 Gemini、Claude 和 GPT-4 系模型。
- **Gemini 翻译做得完整**：
  - `thoughtSignature` 和 Copilot 的 `reasoning_opaque` 双向对应。
  - 工具调用历史会自动修复：生成 id，把结果和调用配对，没有结果的调用补占位。
  - 工具 schema 自动清洗成 Copilot 的 Gemini 模型能接受的形状；不合法的函数名会改名，并在响应里还原。
  - Copilot 对 Gemini 模型不认 `response_format`，comet 照样能让它输出结构化 JSON。
- **任何模型都能联网搜索**（需开启）：googleSearch 由 Copilot 自己的 Responses `web_search` 执行，中间几轮对客户端隐藏，结尾附带 `groundingMetadata` 来源。Codex 的 `/v1/alpha/search` 也用同一套搜索。
- **代理后面的慢推理**：模型思考时 Copilot 可能迟迟不回响应头（实测 30 秒）。超过 20 秒 comet 就先发响应头和保活，Cloudflare 这类代理不会断开，重试照常进行。
- **处理会失败的图片**：Copilot 的 chat 入口请求体超过 5 MiB 就拒绝，Claude 拒收超过 10 MiB 或 8000 px 的图，一张坏图会让之后每一轮都失败。comet 会缩图、裁掉最早的图、去掉坏图，但只在请求原本会失败时才动，而且每轮结果一致。
- **处理 Copilot 读不了的附件**：Word `.docx` 在 Gemini、chat、messages 三个入口都会转成文本。Gemini 入口的小 SVG 图片转成文本。需开启的：视频抽帧成宫格图；其余 SVG 渲染成 PNG；`fileData` 链接自动下载，带 SSRF 防护。
- **客户端看得懂的超长报错**：Copilot 的超限错误被改写成各协议自己的格式（`context_length_exceeded`、`prompt is too long`、Gemini 的 token 数报错），Codex、Claude Code、gemini-cli 会自动压缩历史，而不是直接失败。
- **客户端自带 token**：客户端把自己的 GitHub token 当 API key 发来，comet 就用这个账号处理请求。comet 不保存 token，也没有自己的鉴权，由 GitHub 判断 token 是否有效。支持 OAuth（`gho_`、`ghu_`）和细粒度 PAT（`github_pat_`）。
- **两个实例互相保活**：`install.sh --systemd` 在同一个 socket 上同时运行两个实例。一个崩溃或卡死时（卡死由 systemd watchdog 发现，并把它的 goroutine 栈写进日志），另一个照常服务，systemd 再把出问题的那个重启。压测时分别用 `kill -9` 和 `SIGSTOP` 实测：2116 个请求，没有失败。两个实例通过一个 tmpfs 目录共享每个 token 的 Copilot 凭据和模型目录，文件用这个 token 加密。
- **升级不丢请求**：`comet update` 下载并校验新版本，再由 `comet swap` 用新版本启动另一组实例，旧的那组把在途的流跑完再退出。实测：切换用时 0.6 秒，期间 1009 个请求没有失败；新实例借助共享缓存，第一个请求 3 毫秒就返回（不共享时要 1 秒）。
- **配置少**：一个监听地址就能跑，每个可选功能都有独立开关。

## 性能

| | |
|---|---|
| 二进制 | 单个静态文件，7.8 MB（压缩包 3.3 MB），不依赖 libc，没有运行时依赖 |
| 内存 | 空闲 RSS 约 14 MB；200 路并发流压测，堆内存峰值 55 MiB（这个数字包括了同进程里的假上游和客户端） |
| 请求扫描 | 最好情况约 29 GB/s（5 MB 请求体，几乎全是一张 base64 图片）；真实形状的 5 MB 对话约 1.9–8.1 GB/s（带工具历史 1.9–2.4，纯文本 8.1）；每个请求 1 次内存分配；请求体按字节扫描，从不完整解码，改写时直接拼接字节片段，放得下时就地改写 |
| 代理开销 | 端到端基准测试中（小的流式对话请求，走回环 HTTP，客户端、comet、假上游在同一进程里，每个核同时 16 个请求），三方合计每个请求约用 0.5 ms CPU。这是吞吐量数字，随核数增长：1 核每 0.52–0.55 ms 完成一个请求，2 核 0.29–0.32 ms，4 核 0.17–0.18 ms。其中 comet 自己的份额不到 0.5 ms |
| Gemini 翻译 | 请求翻译最好情况约 4.2 GB/s（5 MB 请求体，几乎全是一张内联图片），工具结果是大段结构化 JSON 的历史约 0.17 GB/s；响应转换时，每个流式文本事件 0 次内存分配 |
| 流式 | 收到就立即刷出；上游走 HTTP/2 长连接，不开压缩；保活 ping 只在事件边界发送。chat、Responses、Messages 的流被上游中途断掉时，以该协议的错误事件结束（一个字节都还没发时回 HTTP 错误），而不是以正常结尾让客户端当成完整回答。例外：要多个 choice 的 chat 流，任何一个 choice 有结束原因就算完整；结尾是从行首和最后 2 KiB 判断的，最后一个事件写法特别时可能被当成完整。Gemini 流另有自己的结尾处理；开启 `COMET_STREAM_CONTINUE` 后，Copilot 在约 10.5 分钟处掐断的 Gemini 流会从已发出的正文接着写，接进同一条流（[说明](docs/configuration.zh-CN.md#流续写)） |
| 内存安全 | 请求体有全局内存预算，缓冲区池化，并发数有上限（每个账号也有，一个客户端占不满全部名额）；下载、视频、附件都有大小限制 |

可以自己复现：`go test -run '^$' -bench . ./...` 和 `scripts/soak.sh`。

## 快速开始

```sh
curl -fsSL https://raw.githubusercontent.com/comet-proxy/comet/main/install.sh | sh
# 可选参数：sh -s -- --version v0.7.3 --dir ~/.local/bin --systemd [--single]
# 也可以从源码装：go install github.com/comet-proxy/comet/cmd/comet@latest

comet           # 监听 127.0.0.1:8787（对外服务用 COMET_LISTEN=0.0.0.0:8787）
```

客户端这样配置，API key 填 GitHub token：

- OpenAI 类客户端：`OPENAI_BASE_URL=http://host:8787/v1 OPENAI_API_KEY=gho_xxx`
- Claude Code：`ANTHROPIC_BASE_URL=http://host:8787 ANTHROPIC_AUTH_TOKEN=gho_xxx`

## 要点

- **接口**：
  - chat、Responses（含 `/responses/compact`）、Messages、embeddings、图片生成与编辑（`/v1/images/generations`、`/v1/images/edits`，gpt-image 模型，不支持流式；请求体超过 `COMET_MAX_BODY`（16 MB）返回 413；`/v1/images/variations` 返回 404）原样透传。
  - Gemini 路径在 `/v1beta/models/...` 下。
  - 模型调错端点时返回 400，并指明正确的端点；该 token 的模型目录里没有的模型返回 404，格式按各 SDK 的习惯（`model_not_found`、`not_found_error`、Gemini 的 `NOT_FOUND`）。
  - `count_tokens` 和 `countTokens` 在本地估算。
- **Gemini 的限制**：
  - 只走 `/responses` 的模型（GPT-5 系）从 Gemini 入口调用返回 400。
  - 不支持 `cachedContent`、googleSearch 以外的内置工具、`candidateCount` 大于 1。
- **凭据**：
  - 客户端把 GitHub token 放在 SDK 放 API key 的位置：`Authorization: Bearer`、`x-api-key` 或 `api-key`，Gemini 路径也可以用 `x-goog-api-key` 或 `?key=`。同时带了几个时，用第一个像 GitHub token 的。
  - 请求里没有 GitHub token 返回 401；GitHub 拒绝 token 或账号没有 Copilot 也返回 401。
  - 所有 token 都先直接用，和 Copilot 自己的 CLI 一样：调 `copilot_internal/user` 确认订阅并取账号的 `endpoints.api`，token 本身当 Bearer。细粒度 PAT（`github_pat_`）和任何应用签发的 OAuth token 都这样用，包括 GitHub CLI 的（`gh auth token`）。
  - OAuth token（`gho_`、`ghu_`）直接用时如果 Copilot 回 401，就改为换成 Copilot 短时 token，并在过期前刷新。
  - 新 token 的第一个请求会等凭据和模型目录；之后都缓存在内存里，一小时不用就丢弃。在 systemd 下，各实例还通过 `/run/comet`（tmpfs，`COMET_SHARED_DIR`）共享这些缓存：文件名是 GitHub token 的哈希，内容用由 token 派生的密钥加密，没有 token 本身就打不开。token 被直接当 Bearer 用时，文件里也存着它，同样用由它派生的密钥加密；除此之外它不写入任何地方，也不进日志。
  - 请求只走它自己 token 的账号，不换号。Copilot 的错误（402 额度、带 `Retry-After` 的 429、5xx）原样返回给客户端。comet 自己的限制也会回错误：服务端满了回 503（`COMET_MAX_CONCURRENCY`、`COMET_BODY_BUDGET`），设了 `COMET_ACCOUNT_CONCURRENCY`（默认关闭）时，一个 token 已有这么多请求在处理就回 429 和 `Retry-After: 1`；访问日志里这种 429 带 `tries=0`，和 Copilot 的 429 区分得开。只在同一账号上重试五种情况：OAuth 的 401（先改为换 token，或重新换一次）、过期的加密推理内容、图片导致的 400、还没收到响应头连接就断了、GitHub 前端回的 502/503/504（响应体是 HTML 或纯文本，不是 Copilot 自己的 JSON 错误）。最后一种再失败时，客户端收到状态码不变的一句固定说明，而不是 GitHub 的 HTML 页面。
  - 能连上 comet 的人都能用自己的 token 使用它，开了 `COMET_FETCH_URLS` 之类的功能还能让 comet 代为下载链接。只对信任的客户端开放，或者在前面放一个做鉴权的代理。
- **可观测**：`/healthz` 不需要 token，退出过程中返回 503；`/stats`（JSON）和 `/metrics`（Prometheus）不需要 token，也不含账号信息，给的是同一批数（运行时、GC、打开的描述符、各项计数），指标列表见[监控](docs/configuration.zh-CN.md#监控)。日志是 logfmt 格式，可以写文件并按大小轮转，任何地方都不会出现 token。访问日志带 token 用量、结束原因和请求设定的输出上限，能看出回答是否被截断；可选开启失败请求抽样（`COMET_CAPTURE_DIR`），保存 Copilot 拒绝的请求体，方便复现。
- **部署**：
  - `install.sh` 从 GitHub Release 下载对应平台的二进制并校验 SHA256；加 `--systemd` 还会装好并启动 systemd 单元，默认是两个实例。
  - `deploy/` 下提供 socket 激活单元和 Dockerfile。单实例重启时不拒绝连接，但新请求要等旧进程把流跑完（最长 `COMET_DRAIN_TIMEOUT`）；不想等就用下面的双实例。

## 双实例与不中断升级

```sh
curl -fsSL https://raw.githubusercontent.com/comet-proxy/comet/main/install.sh | sh -s -- --systemd
```

这条命令会在 `comet.socket` 上启动 `comet@a` 和 `comet@b`，并设为开机自启。如果已经在跑 `comet.service`，会无缝迁移过去：先启动两个实例，再让原来的单实例排空退出。两个实例从同一个 socket 接连接，内核通常把新连接交给其中一个；它一停止接连接，另一个立刻接手：

- 崩溃或被 OOM 杀掉：systemd 1 秒后重启它，重启次数不设上限。
- 卡死：comet 只在自检通过时才向 systemd 报告存活（`WatchdogSec=30s`）。卡住的进程会被 `SIGABRT` 杀掉并重启，所有 goroutine 的栈会写进日志。

不想要双实例时，加 `--single` 只装 `comet.service` 一个实例：重启时连接不会被拒绝，但新请求要等旧进程把流跑完（最长 `COMET_DRAIN_TIMEOUT`）。

升级用下面任意一种：

```sh
sudo comet update                 # 最新版；指定版本：sudo comet update -version v0.7.3
curl -fsSL .../install.sh | sh -s -- --systemd    # 效果相同，还会顺带更新单元文件
```

两种方式都会下载发布包、校验 SHA-256、替换二进制，然后执行 `comet swap`。自己换了二进制的话，也可以手动执行 `comet swap`，它做两件事：

1. 用新二进制启动另一组实例：`comet@c` 和 `comet@d`，下次换回 `a` 和 `b`。systemd 要等两个都报告就绪才返回；有一个启动失败的话，旧的那组照常服务。
2. 不等待地停掉旧的那组。它们停止接新连接，在 `COMET_DRAIN_IDLE`（15 秒）内给已有长连接上的请求回 `Connection: close`，并让在途的流最多跑 `COMET_DRAIN_TIMEOUT`（10 分钟）。这期间新连接都由新的一组处理。

`systemctl status 'comet@*'` 可以看到当前是哪一组在服务；开机启动的是 `a` 和 `b`。上一次切换的旧实例还在排空时，再次切换会被拒绝。不在 systemd 下时，`comet update` 只替换二进制并提示你重启。

各版本的变更和升级说明见 [CHANGELOG.zh-CN.md](CHANGELOG.zh-CN.md)。

## 配置

所有配置都用环境变量设置，没有配置文件；有一个监听地址就能运行。完整的变量表和可选功能说明见 **[docs/configuration.zh-CN.md](docs/configuration.zh-CN.md)**（[English](docs/configuration.md)）。可选功能里，超长报错改写、Word 转文本和 Gemini 入口的小 SVG 转文本默认开启；联网搜索、视频抽帧、SVG 渲染、`fileData` 链接下载、本地超限预检和日志文件默认关闭。comet 所用的 Copilot CLI 版本和 API 版本默认每天跟随 CLI 的稳定版（依据本仓库实测后发布的身份文件），`COMET_CLIENT_AUTOUPDATE=0` 可固定。

## 致谢

comet 处理 Copilot 的方式大量参考了 [@239573049](https://github.com/239573049) 的 [Astra-Gate](https://github.com/239573049/Astra-Gate)（MIT 许可）：账号管理、token 交换和 Copilot 请求细节都是 comet 设计时的重要参考。感谢！

## 声明

comet 调用的是 Copilot 的内部接口，并使用 Copilot 官方工具的客户端标识。请自行确认你的用法符合 GitHub 服务条款。每个请求的用量计入它所带 token 的 Copilot 套餐。
