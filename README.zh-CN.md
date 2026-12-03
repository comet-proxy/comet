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
  - 不支持 `cachedContent`、除 googleSearch 以外的内置工具（codeExecution、urlContext 等）、`candidateCount` 大于 1。Word 文档、视频、`fileData` 链接和 googleSearch 由[可选功能](docs/configuration.zh-CN.md#可选功能)处理。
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

## 配置

所有配置都用环境变量设置，没有配置文件；有一个 token 和一个监听地址就能运行。完整的变量表和可选功能说明见 **[docs/configuration.zh-CN.md](docs/configuration.zh-CN.md)**（[English](docs/configuration.md)）。可选功能里，超长报错改写和 Word 转文本默认开启；联网搜索、视频抽帧、`fileData` 链接下载、本地超限预检和日志文件默认关闭。

## 致谢

comet 处理 Copilot 的方式大量参考了 [@239573049](https://github.com/239573049) 的 [Astra-Gate](https://github.com/239573049/Astra-Gate)（MIT 许可）：账号管理、token 交换和 Copilot 请求细节都是 comet 设计时的重要参考。感谢！

## 声明

comet 调用的是 Copilot 的内部接口，并使用 Copilot 官方工具的客户端标识。请自行确认你的用法符合 GitHub 服务条款。每个账号的用量都计入它自己的 Copilot 套餐。
