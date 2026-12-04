# comet

GitHub Copilot 反向代理：用一个静态二进制，把一个或多个 Copilot 订阅以 OpenAI、Anthropic、Gemini 兼容接口暴露出来。

[English](README.md) · [配置文档](docs/configuration.zh-CN.md) · [架构设计](DESIGN.md)

## 特色

- **主流客户端协议都支持**：OpenAI chat、Responses、Anthropic Messages 原样透传；Gemini API（`generateContent`、流式、`countTokens`）由 comet 翻译。gemini-cli 和 google-genai SDK 可以直接用 Copilot 里的 Gemini、Claude 和 GPT-4 系模型。
- **Gemini 翻译做得完整**：
  - `thoughtSignature` 和 Copilot 的 `reasoning_opaque` 双向对应，会话粘性保证签名落在同一账号上。
  - 工具调用历史会自动修复：生成 id，把结果和调用配对，没有结果的调用补占位。
  - 工具 schema 自动清洗成 Copilot 的 Gemini 模型能接受的形状；不合法的函数名会改名，并在响应里还原。
  - Copilot 对 Gemini 模型不认 `response_format`，comet 照样能让它输出结构化 JSON。
- **任何模型都能联网搜索**（需开启）：googleSearch 由 Copilot 自己的 Responses `web_search` 执行，中间几轮对客户端隐藏，结尾附带 `groundingMetadata` 来源。Codex 的 `/v1/alpha/search` 也用同一套搜索。
- **代理后面的慢推理**：模型思考时 Copilot 可能迟迟不回响应头（实测 30 秒）。超过 20 秒 comet 就先发响应头和保活，Cloudflare 这类代理不会断开，换号重试照常进行。
- **处理会失败的图片**：Copilot 的 chat 入口请求体超过 5 MiB 就拒绝，Claude 拒收超过 10 MiB 或 8000 px 的图，一张坏图会让之后每一轮都失败。comet 会缩图、裁掉最早的图、去掉坏图，但只在请求原本会失败时才动，而且每轮结果一致。
- **处理 Copilot 读不了的附件**：Word `.docx` 在 Gemini、chat、messages 三个入口都会转成文本。需开启的：视频抽帧成宫格图；`fileData` 链接自动下载，带 SSRF 防护。
- **客户端看得懂的超长报错**：Copilot 的超限错误被改写成各协议自己的格式（`context_length_exceeded`、`prompt is too long`、Gemini 的 token 数报错），Codex、Claude Code、gemini-cli 会自动压缩历史，而不是直接失败。
- **多账号号池**：
  - 同一会话固定走同一个账号，让 Copilot 的提示词缓存保持命中。
  - 按状态码冷却：429 按 `Retry-After`，402 一直冷却到额度重置日。
  - 只在客户端收到第一个字节之前换号。
  - 支持 OAuth 和细粒度 PAT 两种 token，tokens 文件热加载。
- **升级不丢请求**：`comet update` 下载并校验新版本，再由 `comet swap` 在两个 systemd 实例之间交接：新实例立刻接新连接，旧实例把在途的流跑完再退出。实测带着一路 40 秒的流和每秒约 20 个请求升级：流完整跑完，没有请求失败，最长等待 46 毫秒；普通重启时新请求要等 12 秒。
- **配置少**：一个 token 加一个监听地址就能跑，每个可选功能都有独立开关。

## 性能

| | |
|---|---|
| 二进制 | 单个静态文件，7.8 MB（压缩包 3.3 MB），不依赖 libc，没有运行时依赖 |
| 内存 | 空闲 RSS 约 14 MB；200 路并发流压测，堆内存峰值 55 MiB（这个数字包括了同进程里的假上游和客户端） |
| 请求扫描 | 约 9.9 GB/s，每个请求 1 次内存分配；请求体按字节扫描，从不完整解码，改写时直接拼接字节片段 |
| 代理开销 | 基准测试中端到端每个请求约 0.1 ms（客户端 → comet → 上游，均走回环 HTTP） |
| Gemini 翻译 | 请求翻译约 1.6 GB/s；响应转换时，每个流式文本事件 0 次内存分配 |
| 流式 | 收到就立即刷出；上游走 HTTP/2 长连接，不开压缩；保活 ping 只在事件边界发送 |
| 内存安全 | 请求体有全局内存预算，缓冲区池化，并发数有上限；下载、视频、附件都有大小限制 |

可以自己复现：`go test -run '^$' -bench . ./...` 和 `scripts/soak.sh`。

## 快速开始

```sh
curl -fsSL https://raw.githubusercontent.com/comet-proxy/comet/main/install.sh | sh
# 可选参数：sh -s -- --version v0.5.0 --dir ~/.local/bin --systemd [--swap]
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

- **接口**：
  - chat、Responses（含 `/responses/compact`）、Messages、embeddings 原样透传。
  - Gemini 路径在 `/v1beta/models/...` 下。
  - 模型调错端点时返回 400，并指明正确的端点；所有账号的模型目录里都没有的模型返回 404，格式按各 SDK 的习惯（`model_not_found`、`not_found_error`、Gemini 的 `NOT_FOUND`）。
  - `count_tokens` 和 `countTokens` 在本地估算。
- **Gemini 的限制**：
  - 只走 `/responses` 的模型（GPT-5 系）从 Gemini 入口调用返回 400。
  - 不支持 `cachedContent`、googleSearch 以外的内置工具、`candidateCount` 大于 1。
- **凭据**：`gho_` 和 `ghu_` 会换成 Copilot 短时 token 并自动刷新；`github_pat_` 直接当 Bearer 用。
- **可观测**：`/healthz` 免鉴权，退出过程中返回 503；`/stats` 和 `/metrics` 需要 key。日志是 logfmt 格式，可以写文件并按大小轮转，任何地方都不会出现 token。访问日志带 token 用量、结束原因和请求设定的输出上限，能看出回答是否被截断；可选开启失败请求抽样（`COMET_CAPTURE_DIR`），保存 Copilot 拒绝的请求体，方便复现。
- **部署**：
  - `install.sh` 从 GitHub Release 下载对应平台的二进制并校验 SHA256；加 `--systemd` 还会装好 systemd 单元。
  - `deploy/` 下提供 socket 激活单元和 Dockerfile。单实例重启时不拒绝连接，但新请求要等旧进程把流跑完（最长 `COMET_DRAIN_TIMEOUT`）；不想等就用下面的双实例。

## 不中断升级

两个实例 `comet@a`、`comet@b`（`deploy/comet@.service`）共用 `comet.socket`，平时只跑一个。先做一次设置：

```sh
curl -fsSL https://raw.githubusercontent.com/comet-proxy/comet/main/install.sh | sh -s -- --systemd --swap
sudo systemctl disable --now comet.service 2>/dev/null
sudo systemctl enable --now comet@a.service && sudo systemctl restart comet.socket
```

之后升级用下面任意一种：

```sh
sudo comet update                 # 最新版；指定版本：sudo comet update -version v0.6.0
curl -fsSL .../install.sh | sh    # 效果相同：检测到 comet@a/b 在跑就会自动切换
```

两种方式都会下载发布包、校验 SHA-256、替换二进制，然后执行 `comet swap`。自己换了二进制的话，也可以手动执行 `comet swap`，它做两件事：

1. 用新二进制启动空闲的那个实例。systemd 要等它报告就绪才返回；启动失败的话旧实例照常服务。
2. 不等待地停掉旧实例。旧实例停止接新连接，在 `COMET_DRAIN_IDLE`（15 秒）内给已有长连接上的请求回 `Connection: close`，并让在途的流最多跑 `COMET_DRAIN_TIMEOUT`（10 分钟）。这期间新连接都由新实例处理。

在线的实例在 `a` 和 `b` 之间轮换，`systemctl status 'comet@*'` 可以看到当前是哪个。上一次切换的旧实例还在排空时，再次切换会被拒绝。不在 systemd 下（或只有一个实例）时，`comet update` 只替换二进制并提示你重启。

## 配置

所有配置都用环境变量设置，没有配置文件；有一个 token 和一个监听地址就能运行。完整的变量表和可选功能说明见 **[docs/configuration.zh-CN.md](docs/configuration.zh-CN.md)**（[English](docs/configuration.md)）。可选功能里，超长报错改写和 Word 转文本默认开启；联网搜索、视频抽帧、`fileData` 链接下载、本地超限预检和日志文件默认关闭。

## 致谢

comet 处理 Copilot 的方式大量参考了 [@239573049](https://github.com/239573049) 的 [Astra-Gate](https://github.com/239573049/Astra-Gate)（MIT 许可）：账号管理、token 交换和 Copilot 请求细节都是 comet 设计时的重要参考。感谢！

## 声明

comet 调用的是 Copilot 的内部接口，并使用 Copilot 官方工具的客户端标识。请自行确认你的用法符合 GitHub 服务条款。每个账号的用量都计入它自己的 Copilot 套餐。
