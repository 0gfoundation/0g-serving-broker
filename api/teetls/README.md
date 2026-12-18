# TeeTLS · 独立 Supply Line

本分支从 Broker 主干提取 TeeTLS，提供一个 Base URL。Shell 直接初始化 Phala dstack、TEE 签名和 HPKE，按模型别名和请求路径分发。没有 Provider 钱包、InferenceServing 注册、链上 ACK、用户余额、Broker MySQL、Event 或 Controller 的启动依赖。Shell 的入口程序不提供模拟 TEE 开关。本地测试使用独立的测试二进制。

```text
可信调用方 → Shell :3080 → 原版 New API → Egress :8080 → HTTPS 厂商
                │               │            │
                ├── dstack       PostgreSQL   │
                └── 证据 socket ──────────────┘
```

## 单一入口与信任边界

- [line.go](line.go) 只接受配置的模型和操作组合。与 Standard 一样使用 `Authorization: Bearer <线路令牌>` 和 JSON 或 multipart 中的 `model`。两个上游同名时示例为 `glm-5.2@aliyun` 和 `glm-5.2@zhipu`。允许唯一的裸模型名。存在 `X-0G-Upstream` 时必须匹配，不能用它覆盖路由。服务类型由 URL 路径决定。
- New API 按原始别名选渠道并映射真实模型，Egress 核对实际渠道、路径、模型、证书和尝试 ID。每个别名只配置一个渠道。配置程序将 RetryTimes 置零并回读；该选项本身不验证渠道映射。
- 线路密钥只给可信调用系统。**同一令牌代表一个租户**，可以读取这一线路的任务。用户级鉴权、任务归属、余额、扣费与重试由接入方负责。不要将线路密钥分发给终端用户。独立测试使用合成数据。
- Router 的 `tee_enabled` 默认关闭，Gateway 默认不加载 TeeTLS 信任策略。两端都显式配置后，Gateway 才会选择匹配的密封线路，验证 Quote、响应签名和路由证明。多厂商密封线路使用 `模型@厂商` 别名，避免缺失厂商标识。

| 接口 | 凭据与处理 |
| --- | --- |
| GET `/v1/models`、`/api/usage/token/` | 线路令牌，返回允许的模型和线路计量名称 |
| GET `/api/pricing` | 兼容 Standard 的匿名读取，过滤厂商、分组和端点。不要在价格描述或标签里放秘密 |
| GET `/api/log/`、`/api/task` | 独立只读入口令牌，分别限定消费日志查询和本线路已登记的视频任务 |
| POST `/v1/chat/completions`、`/v1/messages`、`/v1/responses` | 支持普通和 SSE。密封协议覆盖 Chat 与 Messages |
| POST `/v1/embeddings`、`/v1/audio/transcriptions`、`/v1/audio/speech` | 向量、转写、语音合成。支持密封向量和协议定义的 JSON 转写请求。非标准语音端点需要在 New API 的 supported_endpoint 中声明 POST 方法，路径与本地 PluginPaths 精确一致才会发布 |
| POST `/v1/images/generations`、`/v1/images/edits` | 同步图像请求。异步用 `/v1/async/images/generations` 或 `/v1/async/images/edits`，轮询 `/v1/async/jobs/{id}`。异步结果需要 b64_json。仅当模型默认返回该格式时才省略 response_format。显式指定 url 仅适用于启用 InlineImage 的生成接口，转换为 b64_json 后交付。密封图片仅支持生成 |
| POST `/v1/decisions` | 支持密封 state 和 questions。需有实际提供该操作的 New API 渠道或插件和上游 |
| POST `/v1/videos`，GET `/v1/videos/{id}` 和 `/v1/videos/{id}/content` | 原样保留 New API 的 task_ 公开 ID。只提供主视频下载。视频不接受密封输入 |
| GET `/v1/quote?legacy=false`、`/v1/e2ee/pubkey` | 只读身份信息。独立验证 Quote 签名、DCAP、部署身份、度量值和公钥绑定。历史兼容参数 legacy 缺省为 true |
| GET `/v1/signature/{key}` | 用线路令牌或只读证明令牌查询 ZG-Res-Key。普通响应为五段路由证明，密封响应校验主签名和 routing_proof，两者必须绑定相同的密文摘要 |

普通证据在内存中一次性领取，默认 4096 个槽，完成后保留 30 秒。已发布的普通签名默认缓存 20 分钟。证书指纹只能证明受信程序连接的直接 HTTPS 服务。配置中转站时不能推断其后端真实模型。

## 任务与恢复

[任务管理](line_jobs.go) 通过独立的 AES-GCM 加密目录保存任务。Shell 和 Egress 单副本运行，不能多进程共享同一写入目录。按 24 小时任务量设置 MaxJobs 和 MaxVideoTasks，另外按返回图片尺寸规划磁盘。普通请求无需这些文件。

- 视频由 New API 查询厂商状态，Shell 后台读取 New API 的状态。Egress 只保留成功终态证据，Shell 将终态 JSON 和签名原子落盘后 ACK。创建和终态使用同一签名查询键。以完成状态返回的签名为准，证明覆盖终态 JSON，不覆盖 MP4。下载通过私有 socket，支持受限 CDN 或同源 Bearer 下载。启用 Auth 时同源下载复用该厂商的出口凭证。未配置 Auth 时后者需要 Egress 只读挂载 `/run/secrets/teetls-video-{vendor}`。服务可转发 Range，实际返回 200 或 206 取决于厂商。
- 异步图片在 Shell 内受限并发，接收后先写入进行中状态。完成后保存结果和证明。进程中断时未完成的图片任务在启动后标记失败，不自动重发付费请求。普通异步图片的响应摘要取轮询结果中 data 的原始 JSON 字节。
- 收到厂商成功回包之前、登记任务或落盘失败时，可能已经发生上游消费。通过 X-Oneapi-Request-Id 和专用只读接口核账。任务过期后回收文件，常规签名缓存不跨重启。变更签名者、线路凭据、渠道地址或任务密钥之前先排空任务，保留原密钥用于恢复。

### 故障恢复与对账

视频和异步图片各有 8 个工作槽。视频终态证据默认保留 1 小时，可通过 VideoReadySeconds 调整。若终态证据已不可恢复，轮询返回 failed 和 video_proof_unavailable，禁止下载或使用创建签名代替终态签名。ACK 成功后同步更新本地加密文件。

图片落盘失败时，原工作槽保留结果并以退避方式重试写入，直到写入成功、任务过期或进程退出。查询返回 503 和 checkpoint_pending。仅重试查询，不重新提交图片。若进程在此期间退出，未持久化的结果和请求 ID 可能丢失。

同步请求的上游错误以脱敏 JSON 和状态码返回。若 New API 提供有效的 X-Oneapi-Request-Id，验证失败时也保留它。upstream_response_received 表示是否已收到 New API 的响应，无法据此判断厂商是否扣款。视频失败时只返回必要的任务字段，对账接口将非空的厂商失败原因替换为 video_task_failed。对账后再决定是否重试。

## 独立部署顺序

1. 参考 [line.example.json](deploy/line.example.json) 和 [line.channels.toml](deploy/line.channels.toml) 对齐 New API 分组、别名、模型映射、厂商路径及证据头。一个厂商有多种操作时，逐模型列出 Capabilities。旧版 routes.example.json、plugins.example.json、channels.media.toml 等保留用于旧协议适配器回归，不能直接作为独立入口配置。
   New API 可能将媒体模型默认发布为 `openai`。必须给模型配置与真实服务一致的 endpoints，例如 `{"openai-video":"/v1/videos"}`、`{"audio-speech":"/v1/audio/speech"}`、`{"image-generation":"/v1/images/generations"}`。接入 Router 时，图片生成和编辑要分成两个模型名，例如 `studio-image@alpha` 和 `studio-image-edit@alpha`，各自配置价格、Capabilities、模型映射和端点。编辑模型只声明 `{"image-edit":"/v1/images/edits"}`。同一个别名同时声明两项时 Router 只导入编辑行。价格接口只发布 New API 与本地 Capabilities 的交集。同步后逐项核对 `/v1/models` 和 `/api/pricing`，勿以调用成功推断模型能被 Router 导入。Router 对视频还要求对应的插件计费模式和价格标签，示例联测的固定单价只适用于隔离测试。
2. 发布流水线将该环境审核后的路由文件单独放到 `api/teetls/deploy/production/line.json`，从 api 目录执行 `docker build -f teetls/deploy/Dockerfile -t teetls-line .`。该目录由 Git 忽略。可用 `--build-arg ROUTES=teetls/deploy/production/<文件名>.json` 指定同目录文件。缺文件则构建失败。示例、联测目录和测试源码排除在构建上下文之外。只填写密钥变量名，秘密通过各环境的密钥管理系统注入。固定镜像摘要并记录最终部署清单和插件清单。
3. [compose.line.yaml](deploy/compose.line.yaml) 为独立栈。先启动 newapi-db 和 new-api，在内部网络完成 New API 初始化，配置令牌、单一分组、渠道、插件和价格，再启动 configure、egress、shell。首次启动前准备 PostgreSQL 密码、会话与加密密钥、配置管理员凭据、线路与只读凭据。配置接口与数据库均不发布宿主端口。将独立 HTTPS 入口接到 frontend 网络的 shell:3080，验证 New API 无法直接访问厂商，只有 Egress 可出站。
4. Shell 读取 TEETLS_LINE_TOKEN 和 TEETLS_READ_TOKEN（不同的随机值，各至少 32 字节），内部使用独立的 NEWAPI_LINE_TOKEN 和最小权限的 NEWAPI_READ_TOKEN。configure 单独使用 NEWAPI_ADMIN_USER 和 NEWAPI_ADMIN_TOKEN。语音按字符计量可配置 NEWAPI_TTS_RATIOS，具体费率根据实际报价设定。Shell 和 Egress 分别使用不同的 TEETLS_JOBS_KEY 和 TEETLS_TASK_KEY，各自为稳定的 32 字节随机值，采用 64 位十六进制表示。
5. 独立 Staging 先验证身份，再检查模型目录、价格、鉴权和错误厂商拒绝。随后用小额请求测试明文、密封、流式、媒体、重启和对账。核验实际打包配置和运行时差异后再决定是否接入 Router。不要用待验服务自己返回的度量值作为白名单。

## provider-ops 非链服务部署

新建 Staging CVM 使用[受管部署说明](deploy/managed/README.md)，包括 Owner 变量映射、自动初始化、镜像发布和密钥轮换。原有手动初始化流程不变。

## 本地验证

在 api/teetls 执行 `go test -race -count=1 -mod=readonly ./...` 和 `go vet -mod=readonly ./...`。入口测试在 [line_test.go](line_test.go)，对照协议测试在 [legacy_routes_test.go](legacy_routes_test.go)，后者不会编入运行程序。独立 Docker 联测见 [tests/local](tests/local/README.md)。

### Gateway 只读查询

示例已声明 `"ProofEnv": "TEETLS_PROOF_TOKEN"`。启用时必须提供此变量，并在 Shell 和 Gateway 的密钥管理中设置同一个随机值，长度至少 32 字节，与线路、账单和 New API 令牌分开。Gateway 仅可用此令牌执行 `GET /v1/signature/{key}`。不配置 `ProofEnv` 时沿用原来的线路认证。不要把推理或账单令牌配置给 Gateway。

Router 的 server 和 worker 对同一线路设置 `tee_enabled: true`，聊天、图片生成、语音转写、向量和 Decisions 可在路由预览中声明密封能力。同步图片密封要求 b64_json，按实际交付的图片数填充 usage.output_images，并保留其他用量字段。Gateway 还需要独立配置 `ZG_GATEWAY_TEETLS_LINES_FILE`。切换配置时等 worker 刷新模型后再放量。

### 加密线路的模型准入

- 每个专用模型别名只发布一种端点。Embedding 用 `embedding`，Decisions 用 `decisions`，均按输入 token 收费。Decisions 的输出倍率必须为零。渠道需要匹配实际协议和使用量字段。
- 语音转写用 `audio-transcription`。目前导入 New API 按次收费的模型，Router 发布 `input_unit=request`，一笔成功调用按一次结算。不要将每秒单价填为按次价格。
- 启用 `Line.JobsDirectory` 并提供 `TEETLS_JOBS_KEY` 后，Shell 通过价格接口声明 `async_images`。Router 对按张定价的生成模型开放密封异步任务，按 token 或分档计价的图片仍使用同步入口。Gateway 提交时将厂商和指纹白名单密封，Shell 在生成终态前检查该策略，结果由任务专用密钥绑定。升级顺序为 Shell、Router worker 和 server、Gateway，切换前更新 Gateway 中批准的部署度量。
