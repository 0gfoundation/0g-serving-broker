# TeeTLS 实现与关键配置

基线为 `0g-serving-broker` 的 `901a76c7`。配套文档包括[本地测试范围](local-tests.md)和 [Dev CVM 实测范围](cvm-tests.md)。

**本文的「Broker 实例」指同一个 TeeTLS Shell 进程内的逻辑服务实例。** 例如聊天、视频生成和图片生成可以由一个 Go 进程中的三个逻辑实例同时提供。每个实例只有一个 `service.type`，但可以提供多个模型、对接多家厂商，同一模型也可以来自多家厂商。

## 一台 CVM 如何运行三个 Broker 实例

下面是一种部署示例。A、B、C 是三个独立注册的链上 Provider，共享一个 Shell 进程和一个监听端口。New API 和 Egress 分别运行在自己的容器中，供三个实例共用。

```text
一台 CVM
├── TeeTLS Shell 容器（一个 Go 进程，一个 HTTP 监听端口）
│   ├── 实例 A · 聊天       chat.example.com    钱包 A   业务库 A
│   ├── 实例 B · 视频生成   video.example.com   钱包 B   业务库 B
│   └── 实例 C · 图片生成   image.example.com   钱包 C   业务库 C
├── New API 容器（共享渠道和协议转换能力）
├── Egress 容器（共享 HTTPS 出口和证据服务）
└── dstack（提供 TEE 身份和证明能力）
```

**启动配置**。主实例 A 由 `CONFIG_FILE` 指定，`CONFIG_DIR` 只存放额外实例的配置，每个 `*.yaml` 文件创建一个实例。主配置应放在该目录外，避免重复加载。未设置 `CONFIG_DIR` 时只启动主实例。

```text
CONFIG_FILE=/etc/broker/chat.yaml
CONFIG_DIR=/etc/broker/instances

/etc/broker/chat.yaml              → A  service.type: chatbot
/etc/broker/instances/video.yaml   → B  service.type: video-generation
/etc/broker/instances/image.yaml   → C  service.type: text-to-image
```

**请求分发**。先按 HTTP Host 选择实例，再在实例内按模型和厂商选路。例如请求 `video.example.com/v1/proxy/videos` 先进入 B，随后 B 可按配置选择 MiniMax 或百炼。给 B 增加第二家视频厂商无需增加进程或逻辑实例。图片编辑属于另一种服务类型，若要同时提供，可再添加一个 `image-editing` 实例。

| 范围 | 共享或独立的资源 | 实际影响 |
| --- | --- | --- |
| Shell 进程 | 共享内存地址空间、监听端口、TEE 签名身份和上游适配器 | Shell 重启或崩溃会同时影响 A、B、C。某个实例配置校验失败也会阻止整个进程启动 |
| Broker 逻辑实例 | 各自拥有请求处理器、服务域名、Provider 钱包、链上服务记录和业务数据库，分别配置模型及价格 | 链上每个 Provider 地址只有一条服务记录。业务库可在同一 MySQL 服务上使用不同库名，不能共用同一套请求和账户表 |
| 上游厂商 | 同一实例可以选择多家厂商，不同实例也可以使用同一家厂商 | 厂商数量和逻辑实例数量相互独立。共享 TEE 签名身份不意味着共用 Provider 钱包或余额 |

反向代理需保留原始 Host。实例按 `service.servingUrl` 的主机名区分，端口和路径不能用来区分实例。原生 Broker 对未匹配的 Host 回落到主实例，Router 专用插件入口对未知 Host 返回 404。

代码入口见[配置加载与去重](../../inference/config/instances.go)、[进程启动与实例创建](../../inference/cmd/server/main.go)、[实例内部组件](../../inference/cmd/server/instance.go)和 [Host 路由](../../inference/cmd/server/hostrouter.go)。

## 一次请求如何完成

```mermaid
flowchart LR
  U[用户或 Router] --> S
  subgraph CVM
    S[Shell · Broker] -->|HTTP + 尝试 ID| N[New API]
    N -->|按渠道转发| E[Egress]
    S <-->|Unix socket · 预留和领取证据| E
    S --> D[dstack · Quote 和密钥]
    S --> M[(Broker MySQL)]
    T[Event] --> M
    N --> P[(New API PostgreSQL)]
  end
  E -->|HTTPS| A[厂商 A]
  E -->|HTTPS| B[厂商 B]
  T --> C[链上结算]
  U -.->|查询身份和签名| S
```

1. [Shell](../cmd/shell/main.go) 通过 Broker 的 `providerHooks` 注入 [TeeTLS 转发逻辑](../shell.go)。链上入口复用鉴权、余额、计费、密封请求解密和响应签名。原有 Broker 的默认入口不安装这个适配器。
2. Broker 按模型和 `X-0G-Upstream` 选择厂商。未指定厂商时，在候选项中按基础单价选择，平价时按厂商标识排序。选定后不会因限流或故障切换到另一家厂商。
3. Shell 向 [Egress 证据表](../internal/evidence/store.go) 预留 128 位随机尝试 ID，绑定厂商、操作、模型和请求摘要。New API 负责渠道、协议转换和插件调用。普通渠道透传 `X-0G-Proof-Request-Id`，受限任务插件通过受控的 Accept 参数恢复该头。业务请求 ID、尝试 ID、签名查询键和视频任务 ID 各有用途，不能互换。
4. [Egress](../egress.go) 校验预留、路径和真实请求模型，向配置中的 HTTPS 地址发起请求，验证证书链和主机名，拒绝重定向。内部证明头不会送给厂商。每个预留只允许一次出站。
5. Shell 经私有 socket 领取证据后生成签名。客户端从响应头取得 `ZG-Res-Key`，通过相应入口查询。流式请求须满足结束事件和证据检查，明文失败时尽可能返回 `stream_unverified`，密封流缺少认证终止帧时视为截断。
6. 原生入口由 Broker 记录实际用量，Event 负责后续结算。Router 专用线路沿用 Router 计费。New API 的 quota 是它自己的计量单位，不能与链上 neuron 或厂商美元账单直接相加。

## 支持哪些业务

下表的路径均相对于 Broker 域名。能否使用还取决于服务类型、New API 渠道和厂商模型能力。

| 场景 | 入口和行为 | 约束 |
| --- | --- | --- |
| 聊天 | `/v1/proxy/chat/completions`，支持普通、SSE 和密封聊天 | Messages、Responses 需配置对应协议和路径，不能从聊天成功推断其他接口都可用 |
| 向量 | `/v1/proxy/embeddings` | 走 embedding 服务和该模型的价格 |
| 语音转文字 | `/v1/proxy/audio/transcriptions`，支持 multipart、文本和 JSON 回包 | 比对文件摘要。Whisper 按时长，按 token 的模型需核对 `allowTokenBilledSpeechToText`。付费请求缺计量信息时拒签 |
| 图片生成、编辑 | `/v1/proxy/images/generations`、`/v1/proxy/images/edits`。异步改用 `/v1/async/images/…`，轮询 `/v1/async/jobs/{id}` | 申请张数用于预留，按可交付的图片数量计费。异步由 Broker 排队。密封异步生成有 Dev 实测 |
| 视频 | `POST /v1/proxy/videos`，随后 GET 同路径下的 `/{id}` 和 `/{id}/content` | 明文异步任务，查询和下载校验所有权。支持 JSON 或 multipart 输入，厂商可再限制 |
| Router 专用线路 | `/teetls/{vendor}/v1/audio/speech`、同前缀的 `chat/completions` 和 `responses` | 默认关闭，单独的 Bearer 凭据和模型白名单，不受理密封请求。TTS 可能返回音频或链接 |
| 身份与证明 | `/v1/quote`、`/v1/e2ee/pubkey`、`/v1/proxy/signature/{key}` | 专用线路用同一入口域名和授权凭据查询 `/teetls/signature/{key}`。不支持 Realtime WebSocket |

## 证明能回答什么

- **运行身份**。客户端可验证 dstack 的 TDX Quote、启动度量、签名地址、加密公钥绑定和链上 ACK。启动度量的允许值来自部署准入策略。手工替换的二进制、New API 数据库和插件配置需要另外核验。
- **请求与响应**。常规明文路由证明的签名文本由冒号分隔的五项组成，依次为请求摘要、响应摘要、`centralized`、厂商标识、叶证书 SHA-256 指纹。密封客户端还应检查主签名与 `routing_proof` 的绑定。异步图片签名覆盖轮询中 `data` 的原始 JSON 字节，解析再序列化可能改变摘要。
- **上游连接**。证书指纹可被多个请求共享。可信度来自受信代码对实际连接、请求、响应和签名的关联。若 Origin 指向中转站，只能证明连接到了中转站。证书无法独立证明厂商内部实际执行了哪个模型。启用 `AllowConversion` 后信任 CVM 内的协议转换代码，无法要求转换前后逐字节相同。
- **加密边界**。密封请求在 Shell 解密，CVM 内转换组件可处理明文，厂商也会收到推理内容。视频证明覆盖终态 JSON，下载的 MP4 字节不在签名内。TTS 若返回 URL，签名覆盖该回包。

## 配置一条厂商线路

先从 [service.example.yaml](../deploy/service.example.yaml)、[routes.example.json](../deploy/routes.example.json) 和 [channels.example.toml](../deploy/channels.example.toml) 对照同一个厂商标识。示例中 `glm-5.2` 有 `aliyun` 和 `zhipu` 两条报价。指定 `X-0G-Upstream: zhipu` 时，应命中智谱条目、对应 New API 分组和 Egress 的智谱 Origin。

| 位置 | 关键字段 | 配置要求 |
| --- | --- | --- |
| Broker YAML | `service.type`、`providerType`、`verifiability`、`servingUrl` | 示例为 `centralized` 和 `TeeML`，由 TeeTLS 专用入口加载，关闭 `targetTLSProxy`。servingUrl 是向调用方公布的服务地址 |
| 模型与价格 | `model`、`providerIdentity`、`targetUrl`、`modelPricing[]` | 有价格表时用条目选路定价，缺省的厂商和目标地址分别继承服务级字段。无表时使用服务级模型及目标。targetUrl 填真实 HTTPS 基址，与 Origin 完全一致 |
| 路由 JSON | `ZG_TEETLS_CONFIG`、`NewAPI`、`Vendors` | 后两项在 JSON 中。每家配置 `Origin`、`TokenEnv`、`Models`、`Operations`。模型映射及路径必须与渠道一致。同一 Provider 的同一 Origin 只声明一个身份 |
| New API | 分组、令牌、Base URL、请求头 | 每家独立分组和令牌，组内每个模型只指向一个渠道。渠道 Base URL 形如 `http://egress:8080/zhipu`。TokenEnv 指向 Shell 使用的 New API 令牌变量。厂商推理密钥配置在渠道 |
| 启动检查 | `NEWAPI_URL`、`NEWAPI_ADMIN_USER`、`NEWAPI_ADMIN_TOKEN` | [configure](../cmd/configure/main.go) 设置并回读 `RetryTimes=0`。仍需检查渠道唯一性。管理凭据仅给配置程序 |
| 服务间入口 | `PluginAccessEnv`、`PluginModels`、`PluginTokenEnv`、`PluginGroup`、`PluginPaths` | 入口密钥至少 32 字节。专用令牌与原生令牌分离。按实例 Host 限制入口、定价、对账与签名，反向代理保留 Host |
| TTS 单价 | `NEWAPI_TTS_RATIOS` | 按字符收费的原生语音渠道可配置 `{"qwen-audio-3.1-tts-plus":15}`。这是 Dev 示例。仅对指定模型设置输入倍率、清零输出倍率并移除固定价。选项持久化，撤销需恢复原值，独立计费插件勿套用 |

图片按 `per_image` 定价，需核对 Router 能否同步 `pricing.image`。视频按模型选择 `per_video_second`、`per_video_token` 或适用的分档规则。参考[图片配置](../deploy/service.image.example.yaml)、[编辑配置](../deploy/service.edit.example.yaml)、[转写配置](../deploy/service.speech.example.yaml)和[视频配置](../deploy/service.video.example.yaml)。

## 证据保存和视频下载

| 对象 | 默认值或期限 | 回收与恢复 |
| --- | --- | --- |
| 普通尝试 | `MaxAttempts=4096`，`TimeoutSeconds=600`，`ReadySeconds=30` | 内存保存，Take 后删除，取消释放，5 秒扫描过期项。私有 socket 默认 `/run/teetls/evidence.sock`，可查 `GET /stats` |
| 已发布签名 | `MaxCachedProofs=65536`，默认 20 分钟 | 和证据槽独立。原生入口可用 `chatCacheExpiration` 调整。缓存满会拒绝新申请 |
| 视频映射 | `MaxVideoTasks` 默认跟随 MaxAttempts，上限 100000，映射保留 24 小时 | 按保留窗口内的累计任务数规划。提交时保存上游和公开任务 ID 的映射，中间状态无需长期占用普通证据槽 |
| 视频终态 | `VideoReadySeconds=3600`，最大 86400 | 成功轮询后保存该次响应摘要和 TLS 证据，后台领取、结算、发布签名并 ACK，删除终态证据，保留下载映射。ACK 后 Shell 重启不能从映射重建签名 |

启用 `videoPoll.enabled` 并配置轮询、扫描、租约和最大轮询时间，按 [Shell 启动校验](../cmd/shell/main.go) 留足恢复窗口。Shell 用 `TEETLS_REGISTRATION_KEY` 和独立登记卷，Egress 用 `TEETLS_TASK_KEY` 和绝对路径 `TaskDirectory`。两个密钥各为独立稳定的 32 字节随机值，编码为 64 位十六进制。任务未排空时不要替换密钥或路由。视频提交原始请求体上限 16,777,215 字节，Content-Type 最长 255 字节。

- **临时链接**。现有厂商驱动通过 `VideoFormat` 解析终态，按 `AssetHosts` 校验 CDN 地址，无厂商凭据下载，拒绝跳转。
- **同源鉴权**。按[专用示例](../deploy/video-auth.example.json)配置 `VideoFormat=openai`、`VideoPollPrefix=/videos/` 和显式正整数 seconds。用 [plugins.py](../deploy/plugins.py) 的 `--openai-video-model` 生成驱动，渠道类型 61，插件键 `teetls-openai-video`。仅 Egress 挂载只读裸密钥 `/run/secrets/teetls-video-{厂商标识}`。Shell 授权后通过 socket 触发下载，Egress 从已绑定任务构造同源路径，不采信响应提供的外部链接。支持上游接受 JSON 的这一类接口，未实现 file_id 换链和视频内嵌 Base64。

部署时参考[基础覆盖文件](../deploy/compose.teetls.yaml)、[媒体覆盖文件](../deploy/compose.media.yaml)和[操作说明](../README.md)。Shell 与 Event 使用相同版本和服务配置。New API、数据库、证据 socket 均不向公网开放。下载与计费异步进行，任务恰在最后一次轮询后完成时可能出现可下载但未结算的情况，需核对厂商账单。
