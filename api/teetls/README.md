# TeeTLS · Broker + New API + Egress

## 入口

在 api 目录构建 `go build -o ./bin/ ./teetls/cmd/...`。主命令为 shell、egress 和 configure，另有 0g-inference-event、0g-validate-config 和 0g-controller 三个配套入口。部署镜像使用 `docker build -f teetls/deploy/Dockerfile -t teetls-local .`。构建前复制 routes.example.json 为实际路径配置并通过 --build-arg ROUTES=teetls/deploy/routes.json 选入镜像，只放环境变量名。不要把密钥放入构建上下文。

Shell 通过 inference/cmd/server.Run 在各个实例的 providerHooks 上注入专用上游适配器。现有服务保留链上注册、API Key、账户与结算、Quote、HPKE、响应签名与签名查询。原版 Broker 启动入口不会安装适配器。单进程多实例沿用 CONFIG_DIR，每个实例有独立域名、服务类型、钱包和业务库，共享 TEE 身份。聊天、转写和 embedding 沿用原有 modelPricing 路由。TeeTLS 的 video-generation、text-to-image、image-editing 也支持同一服务内按模型和厂商分别路由和定价。一个服务仍对应一种服务类型。

## 接入步骤

1. 以 provider-deploy 的 testnet-6-qwen-v4 为基础。合入 deploy/service.example.yaml 的服务配置，并替换域名、模型、能力、价格和钱包。去掉单模型的 modelAliases、upstreamModel、厂商 additionalSecret。service.targetUrl 及每条 targetUrl 保留真实厂商 HTTPS 基地址，且须与 routes.json 的 Origin 一致。不要开启 targetTLSProxy。集成层内部改走 New API，真实厂商密钥只交给 New API 渠道。
2. 按 deploy/channels.example.toml 在专用 New API 配置每个厂商独占的分组和令牌，限制每个模型只有一个目标渠道。令牌使用裸值，Shell 自动加 Bearer。New API 每次出站透传 X-0G-Proof-Request-Id。官方镜像的内网访问策略需允许本 CVM 的 egress:8080。New API 仅连内部网络，管理端和数据库不发布外部端口。按现有供给线方式预置管理员、定价、渠道、分组和插件。configure 设置并读回系统选项 RetryTimes=0，凭证缺失或无法确认时停止启动。

   对按输入字符收费的原生 OpenAI 格式语音合成，可选配置 `NEWAPI_TTS_RATIOS='{"qwen-audio-3.1-tts-plus":15}'`。示例取自 Dev 测试，按每美元 500000 quota、每字符 0.00003 美元、分组倍率 1 计算。部署时按实际费率配置，勿填使用独立计费表达式的任务插件。configure 仅对列出的模型设置 ModelRatio，将 CompletionRatio 和 AudioCompletionRatio 置零，再移除优先级更高的 ModelPrice 并回读验证。请在停止接单且无人同时编辑价格时运行，多项更新不具备事务性。选项持久化在 New API，清空环境变量只会停止写入，回滚需恢复原选项。
3. 使用 deploy/compose.teetls.yaml 覆盖测试网基础 Compose。确认最终合并清单中入口、事件服务、MySQL、dstack、镜像摘要、网络隔离和环境变量。部署前将镜像引用固定为批准的 digest，审核并记录完整 Compose 与插件、渠道及运行时配置。可变数据库内容不会因镜像固定而自动获得度量。启动后按现有 Provider 流程完成 signer ack 和 Gateway 部署准入。

   事件服务和 Broker 读取同一份配置，覆盖文件会同步替换事件服务镜像。若另外部署控制器，使用同一 TeeTLS 镜像的 0g-controller。离线校验使用同一镜像的 0g-validate-config。三个配套入口只开启相同的配置校验规则，不读取 New API 令牌，不挂载证据 socket。原版可执行文件不会接受这些扩展。
4. 普通请求和密封请求走原 Broker 接口。外壳发起每次 New API 请求前从本地 Unix socket 预留 128 位随机 ID。代理只为该 ID 允许一次出站，使用静态映射、实际请求模型与证书主机名校验，拒绝重定向。Shell 确认证据后将指纹交给原签名流程。证据 socket 只挂载给 Shell 和 Egress，两个进程使用相同 UID。GET /stats 只在该 socket 上提供。
5. 普通证据默认有 4096 个槽，处理期限 600 秒，完成记录保留 30 秒。Take 立即删除，取消主动清理，五秒兜底扫描。视频提交也走普通证据通道，视频终态另行确认。

启用 PluginAccessEnv 时，Shell 启动会按 Controller 的规则核对主实例与 CONFIG_DIR 中各实例的上游。每个启用 PluginModels 的厂商名称和 Origin 必须与某个实例的 providerIdentity 和 targetUrl 成对匹配（含 modelPricing 条目）。运行时按各实例 servingUrl 的 Host 分别限制推理、模型、定价、日志和签名查询。反向代理须保留原始 Host，未知 Host 或其他实例独有的厂商会返回 404。签名需从发起请求的域名查询，两个域名即使授权同一厂商也不共享签名缓存。只配置 routes.json 不足以开放插件。模板是厂商清单，按实际服务裁剪。例如只部署 service.video.example.yaml 时可保留 bailian 的 PluginModels，删除其余未声明厂商的 PluginModels 或移除这些厂商。不要为通过校验虚构服务或价格。只用原生接口时移除 PluginAccessEnv。此检查不替代启动后核验实际 quote 和上游记录。

MaxAttempts 限制在途证据数量。证据槽位耗尽时，原生同步入口和插件入口在调用 New API 前返回 HTTP 503。原生入口监控归为本地容量不足，插件入口没有逐请求归因，可查 Egress 的全局 Rejected 计数。异步入队后的证据错误通过任务状态报告。MaxVideoTasks 单独限制视频任务映射（默认沿用 MaxAttempts，上限 100000），应按保留期内累计任务数配置。出口代理在 New API 转发后、调用视频厂商前检查该上限，满时出口返回 503，外层状态码取决于 New API。

## 图片模型的 Router 版本要求

多厂商出图、编辑需要 Router 的 fanOutPrices 支持 pricing.image（每张 wei）。0g-router d54dc994 默认要求两项 token 价格，会跳过这些模型。升级到已支持的版本，或在该 Router 版本上应用 [兼容补丁](deploy/router-image-pricing.patch)，在 backend 运行 `go test ./pkg/contract` 后重新构建部署 Router。补丁不会随 Broker 自动生效。上线前确认同步后每个厂商都有独立的模型记录，input_price 为 0，output_price 等于对应的每张价格。禁止填造 token 价格来通过准入。

## 媒体计费与清理

- TeeTLS 图片生成和编辑将申请张数保留在请求上下文或异步任务中。持久化账单在收到实际图片前保持零用量，结算不会提前取走。同步请求和异步任务只接受可解码的 b64_json 并检查 PNG、JPEG 或 WebP 文件头，不做完整像素解码。Base64 异常、文件头不匹配或无图片时失败，不按申请张数收费。白名单异步任务收到上游 HTTP 响应后记一次对账，无法解析时记零张，可解析时即便后续签名或存储失败也记录实际张数。
- Shell 和 Event 必须使用配套版本。TeeTLS 视频和图片的零用量记录至少保留 25 小时，覆盖最长 24 小时的处理窗口和 1 小时重启余量。进行中的异步图片任务、已登记待轮询的视频继续独立保护。清理延迟不延长推理、证据或结算期限。升级前排空旧版任务，旧版已写入的申请张数不会自动修复。
- 视频 POST 的原始请求体（含 multipart 边界）不得超过 16,777,215 字节，Content-Type 最长 255 字节。超过限制将在发往 New API 前返回 HTTP 413。配置更大的 MaxBodyBytes 不会扩大数据库字段。

## 视频证据和异常恢复

视频实例还需要给 Shell 单独设置 TEETLS_REGISTRATION_KEY（稳定的 32 字节随机密钥，64 位十六进制），挂载独立可写持久卷到 /var/lib/teetls/registrations，可通过 TEETLS_REGISTRATION_DIR 修改目录。不要与 Egress 共用密钥或卷。compose.media.yaml 提供挂载示例。

可估算的付费视频在调用厂商前按钱包检查余额并写入预留。提交失败释放，受理后在同一事务登记所有权、轮询任务并核对预留。等待恢复的任务继续占用余额。若提交期间进程崩溃且没有登记记录，孤立预留由 Event 的零用量清理任务回收（至少 25 小时）。白名单任务按原始接收小时对账。数据库暂时不可用且重试失败时，Shell 将任务参数、请求体、所有者和预留金额加密保存，返回 HTTP 202、ZG-Registration-Status: pending 和任务 ID。请保留 ID 并稍后查询，避免重新提交。恢复前无法验证所有权，查询可能暂时被拒绝。启动时及每个 scanInterval 按 Provider 回放，成功即删除恢复文件，不重新调用厂商，不延长原有截止时间。冲突或无法保存恢复记录时返回脱敏 500。恢复目录专用，文件数上限为 MaxAttempts。监控日志、待恢复文件和剩余磁盘，排空后再换密钥或升级。厂商受理到本地持久化之间的进程崩溃、持久卷丢失或超过结算期限仍需人工对账。

只要路由表包含 /videos，Egress 就需要绝对路径 TaskDirectory、独立可写卷和稳定的 TEETLS_TASK_KEY（32 字节随机密钥的 64 位十六进制表示）。只给 Egress 下发该密钥。每个任务有一份 AES-GCM 加密文件，文件名绑定为附加认证数据。先同步临时文件，再原子替换并同步目录。启动时校验密钥和路由摘要，恢复未过期任务。旧版本没有保存指纹，升级或更换密钥、路由前需要排空任务。

1. 提交时保存任务映射和请求摘要。中间状态不保留证书。成功终态出现时先保存厂商响应摘要、域名和叶证书指纹，再向 New API 返回成功。视频任务默认最多 4096 个，映射和 CDN 地址保留 24 小时。视频证据从终态开始计算 VideoReadySeconds，默认 3600 秒，最大 86400 秒。每个视频实例启动时要求保留期至少覆盖 TimeoutSeconds + maxPollDuration + leaseWindow + scanInterval + 60 秒。最后一分钟留给补签扫描。升级前排空旧任务，删除显式的短配置或调高它，Shell 和 Egress 使用同一份配置。若 Egress 的保留期更短，提交会在请求厂商前被拒绝。证据保留不会延长 Broker 的任务结算截止时间。
2. 后台轮询进程通过私有 socket 领取证明。首次领取绑定厂商、任务、请求记录 ID、请求和终态响应摘要。相同绑定可重试，不同绑定拒绝。以 New API 插件作为受信任的协议转换组件，厂商原始响应和 Broker 渲染结果有各自的摘要。
3. 结算成功的工作进程发布签名，随后发出幂等 ACK。确认后删除指纹等证据，保留已确认标记和下载映射。未领取或未确认的证据由过期扫描清理。
4. 每 15 秒检查已领取至少 30 秒、仍未确认的任务。仅对本实例数据库中已完成的任务重新取得终态，核对绑定后补签并确认，不重复扣费。尚未结算的任务仍由正常调度器恢复。若返回字节改变、记录过期或密钥丢失，无法补签。ACK 后的签名仍使用原 Broker 缓存，Shell 重启不会从已删除的证据恢复签名。文件加密无法检测整个卷被回滚到旧快照。

### 按任务 ID 鉴权下载

现有厂商的临时链接沿用 AssetHosts 校验和无凭据下载。对于提交、查询、下载分别使用 `POST /videos`、`GET /videos/{id}`、`GET /videos/{id}/content` 的同源 Bearer 接口，可选用 [video-auth.example.json](deploy/video-auth.example.json)。以下示例从 api/teetls 执行。

```sh
python3 deploy/plugins.py ../../../0g-router/supply-lines/newapi/plugins /tmp/teetls-plugins --openai-video-model studio-video
```

1. 替换示例域名、版本前缀和模型 ID。多个模型重复传入 `--openai-video-model`。在独立 New API 实例上传并启用生成的 `openai-video.js`，渠道类型 61，设置 `task_plugin_key=teetls-openai-video`、Base URL `http://egress:8080/studio`，为该厂商配置独立分组和令牌。按实际合同配置插件 seconds 单价和 Broker 的 per_video_second 价格。这里的 studio 是 Vendors 中的厂商标识。
2. 仅在 Egress 中将对应厂商下载凭据只读挂载为 `/run/secrets/teetls-video-studio`。文件内容为裸密钥，优先使用同账户下载专用凭据。启动时按厂商读取，轮换后重启 Egress。缺失或格式错误会阻止启动。Shell 的 LINE_STUDIO 仍为 New API 分组令牌。保持前述任务卷、登记卷和两个加密密钥。
3. 传入明确的正整数 seconds。支持 JSON 和 Broker 规范化后的 multipart，插件向上游发 JSON。仅适用于接受这种请求体和 queued/in_progress → completed/failed 状态的厂商。若厂商仅接受原生 multipart、跨域跳转或 file_id 换链，需要单独适配。
4. Broker 核验用户归属后，通过 Unix socket 请求视频。Egress 仅对已完成、未过期且厂商与配置匹配的任务，使用已保存的上游 ID 构造固定路径。忽略返回的下载链接，拒绝跳转，下载密钥不进入任务记录。HTTP 插件入口不能触发带密钥的文件下载。Range 是否返回部分内容取决于整条链路，客户端需兼容 200 和 206。

## 路由与转换

Operations 是 Broker 路径到厂商相对路径的精确映射。普通 OpenAI 兼容渠道可自动剥离 New API 加上的 /v1 前缀。Models 是 Broker 发给 New API 的名称到真实厂商请求模型名的白名单。每个 vendor 对应一个独立的 New API token。走带别名的聊天渠道时，可以把 Broker 条目 upstreamModel 设为 model@identity，再在 Models 和 New API 配置实际映射。

默认校验请求与响应的完整字节摘要，任一字节变动都会拒签。适配器重编码 JSON、Multipart、SSE 或任务插件转换协议时，需要审核转换代码与配置并为该厂商显式启用 AllowConversion。该模式信任同 CVM 的转换组件，检查关联 ID、厂商、路径、模型与已验证连接，跳过两侧字节相等检查。示例 routes.example.json 的两条聊天路由启用该模式，以兼容 New API 重编码。/chat/completions 额外比较 JSON 规范化后的 messages、tools、functions 和 choices，流式按顺序比较每帧非空 choices。使用量、采样参数、协议转换和其他接口仍需信任 CVM 中的组件。变更镜像、插件、渠道或模型映射时需要复核。五段证明绑定 Broker 的收发内容。明文聊天的请求摘要使用自动补充 stream_options、改写模型名或参数之前的原始字节。对密封请求使用原协议的密文绑定。以经过审核的最小渠道集合启用转换。

SSE 可以先返回部分内容。外壳在看到 finish_reason 或结束事件后暂存尾部，读取至 EOF 并核验证据后才放行。单行和结束行之后的尾部各限 1 MiB。原生聊天和转写还需等签名缓存写入后才发送结束帧。密封聊天需要同时发布密文签名及嵌套路由证明。证据或签名失败会中断流，原生 Broker 不对此次失败请求计费。调用方需检查结束事件和证明，不能仅凭 HTTP 200 确认成功。上游厂商可能已经产生费用。

视频任务遇到不支持的 seed、camera_fixed 或 output_format 时会拒绝提交。补签失败按批次输出失败数及首个失败阶段。Unix socket 的 GET /stats 提供进程累计值 CheckpointCleanupFailures。过期凭据立即停止提供，磁盘清理失败每 5 秒重试，持续增长时应检查挂载、空间和权限。清理成功前加密文件可能仍在磁盘上。

## 多媒体配置

在 api 目录构建与当前 Router 插件源码匹配的驱动。

```sh
python3 teetls/deploy/plugins.py ../../0g-router/supply-lines/newapi/plugins /tmp/teetls-plugins
```

构建器只写输出目录。生成六个视频驱动、两个 TTS 驱动及一个图像驱动。部署时上传并激活生成版本，保留相应插件的定价规则。给新增的 teetls-minimax-h3 设置按 seconds 计量的任务价格。插件接口或源码变更需要重新审核。channels.media.toml 是配置片段，按启用的厂商选取渠道、令牌组和模型，不要叠加 Router 的默认同名直连渠道。

使用 deploy/plugins.example.json 作为媒体路由模板，也可把 Vendors 和相关顶层项合入聊天配置。替换示例域名和 AssetHosts（精确的 HTTPS CDN 主机名，不支持通配符）。deploy/compose.media.yaml 叠加在 compose.teetls.yaml 后，删除未启用的令牌行。TokenEnv 指向原生 Broker 的 New API 令牌。启用 PluginAccessEnv 时，每个带 PluginModels 的厂商还必须设置 PluginTokenEnv（示例 LINE_*_ROUTER），指向另一枚独立命名的令牌。两枚令牌可授权同一厂商渠道。各厂商、各入口之间复用令牌会导致启动失败。NEWAPI_UPSTREAM_* 留在渠道配置中。按服务类型选择 service.video.example.yaml、service.image.example.yaml、service.edit.example.yaml 或 service.speech.example.yaml，合入完整的 Provider 配置。示例价格仅用于说明。CONFIG_DIR 中每个实例单独配置 servingUrl、钱包和业务库。相同服务类型的不同厂商可以共用一个实例。

- 同一个 model 可列多次，每条 providerIdentity 不同。未填写的 providerIdentity 和 targetUrl 分别继承服务值。X-0G-Upstream 指定精确组合，未指定时按基础单价选最低的条目，价格相同时按厂商标识排序。没有跨厂商重试。相同视频模型的条目需使用同一种 billing.mode。
- 图像使用 per_image，USD 价格写在每条 outputPriceUSDPerImage，NATIVE 使用 outputPrice，输入价为零。付费请求在准入时固定厂商和单价，按申请张数预留，成功按实际张数结算，失败释放。每个业务库只运行一个 Shell 实例，同一钱包的同步和异步请求在该进程内串行执行余额检查和预留写入。重启会释放旧进程未完成的图片预留。白名单用量按提交时间归入 UTC 小时。明文图片使用 URL 返回时，同步证明绑定实际返回的 JSON 字节，异步证明绑定查询结果中 data 字段的原始 JSON 对象，不含外层任务元数据。下载文件内容不包含在 URL 证明中。视频后续查询与下载使用创建时保存的厂商，忽略后续请求的厂商选择。保留原有数据库结构。
- second-editor 是第二家兼容服务的配置占位，需要同步替换路由与服务配置中的域名，或从路由、渠道、Compose 和服务配置中删去该渠道。

| Broker 接口 | 路由和证明范围 |
|---|---|
| POST /v1/proxy/audio/transcriptions | OpenAI 兼容 multipart 转写，复用 Broker 普通请求、流式和原来支持的密封转写。转发前比对 file 内容摘要，允许重建 multipart 边界。非流式纯文本请求在内部改用带用量的 JSON（Whisper 使用 verbose_json），返回纯文本并按原请求和可见文本签名。付费请求缺失可用的计量信息时拒签，流式请求不发送成功结束事件。Whisper 按时长，token 类转写沿用 allowTokenBilledSpeechToText 开关。 |
| POST /v1/proxy/images/generations、/images/edits | OpenAI 兼容生成和编辑，复用同步及 Broker 异步任务。TokenHub HY、Seedream 插件只使用生成接口。InlineImage 校验厂商返回的单张图 URL 与插件结果一致，通过私有 socket 领取凭据，由 Egress 无凭证下载白名单图片并交给 Shell 转成 b64_json。 |
| POST /v1/proxy/videos | JSON 或 multipart，支持首帧 URL、图片文件，MiniMax H3 支持 input_reference.file_id。厂商插件决定具体可用的输入类型。视频沿用原来明文任务协议。 |
| GET /v1/proxy/videos/{id} 及其 /content | Broker 验证任务所有权。签名绑定终态状态 JSON。视频文件通过已校验的 CDN 或同源鉴权接口下载，不计入这份签名。 |
| POST /teetls/{vendor}/v1/audio/speech | 单独的 Router 服务间入口，支持直接音频或返回 URL 的插件。比对合成文本摘要，URL 插件还需匹配厂商返回的地址。签名覆盖实际回包，URL 模式不覆盖下载后的音频。 |

推理入口使用固定上游路径，不透传客户端查询参数。异步图片由 Broker 在本地排队，New API 的图片接口须同步返回结果，不依赖旧翻译器的 wait=true 参数。此限制不影响 quote、鉴权和日志查询的本地参数处理。

### 视频任务

- New API 使用 task_ 加 32 位字母数字，Broker 对外仅使用后 32 位以符合 Router 的长度限制。创建时 Egress 在请求厂商之前预留容量，收到响应后绑定 publicTaskId 和厂商任务 ID。轮询只允许对应厂商的精确路径。用户读取状态不会消费终态凭据，后台轮询进程在结算前绑定证据，成功写入结算结果并发布签名后再确认删除。创建和终态复用 ZG-Res-Key。
- videoPoll.enabled 必须开启。maxPollDuration 必须大于 pollInterval 与 scanInterval 之和，并为厂商生成和调度延迟留足时间。下载按所有权授权，不等待计费。任务在最后一次轮询与超时之间完成时，可能已可下载但未入账。超时释放预留，不追扣，需对照厂商账单核查。模型计费使用 Broker 的 billing 配置。HappyHorse、MiniMax H3、Seedance 2.0、2.5 的 vendor 分别对应 dashscope、minimax、seedance-2.0、seedance。Seedance 按 token 结算时配置 per_video_token 与 tokenPriceTiers。生成驱动从厂商轮询回复提取时长、分辨率与用量。Vidu、PixVerse、TokenHub MiniMax 需要请求显式提供正整数 seconds，便于厂商只返回 token 数时走 Broker 的时长回退。额外模型没有现成的预冻结规则时，不要套用其他厂商的费率或预估规则。
- Seedance 2.0、2.5 仅按输出时长预留费用。Shell 在调用 New API 前拒绝视频参考输入，仍允许文本和图片参考。更新部署时需重新生成并加载 Seedance 插件（.teetls.3），以优先使用厂商 content.resolution 进行对账。
- 支持的驱动和渠道以 deploy/channels.media.toml 为准。Seedance 的模型映射必须同时出现在 New API 与路由表中。HappyHorse 1.1 按输入类型选择 t2v、i2v、r2v，Shell 独立核对实际厂商模型名。AssetHosts 需要包含任务返回的视频和末帧所在主机。下载不带厂商 API 密钥，不跟随重定向。

### Router 服务间接口

设置 PluginAccessEnv 指向专用随机令牌变量，长度至少 32 字节，仅向授权 Router 开放。POST /teetls/{vendor}/v1/audio/speech、/teetls/{vendor}/v1/chat/completions 或 /teetls/{vendor}/v1/responses，取返回头 ZG-Res-Key，然后带相同 Bearer 凭证 GET /teetls/signature/{id}。PluginPaths 可以改写 New API 内部路径，也接受 Router 按定价表拼接的 TTS 插件前缀。可将 Router 的 line BaseURL 配为 https://入口域名/teetls/{vendor}，按需配置 New API 的只读结算凭据。

MaxCachedProofs 默认 65536，独立于 MaxAttempts。原生 Broker 每个控制器和每个插件域名分别计容。请求转发或异步入队前预占签名槽位，失败释放，成功保存 20 分钟（原生入口可用正数 chatCacheExpiration 调整）。满时立即返回 503。按峰值并发和 20 分钟内成功请求数规划容量。

同步非流式请求在发送成功响应前发布证明，异步图片签名失败记为任务失败。视频是例外。厂商已接受且轮询任务已落库时，创建签名失败返回 HTTP 202、ZG-Proof-Status: pending 和任务 ID，不返回 ZG-Res-Key。继续查询原任务并验证终态证明，避免重复提交。提交、轮询和下载分别记录本地调用标识，提交标识取请求 ID 摘要，不向厂商传递内部标识。

密钥轮换需摘流、排空任务并等待签名查询窗口结束，随后重启、重新验证 quote 和链上 signer 再接流。当前不支持进程内热轮换。

定价接口只返回 PluginModels 授权模型、相关端点和单个线路组的倍率。PluginGroup 默认取 teetls- 加厂商名，其他组名需要显式填写，与 New API 令牌及 Router 线路组保持一致。该组必须出现在匿名定价表。

Shell 推理日志记录 attempt、Router X-Request-ID（如有）、New API 请求号、签名查询键和异步图片任务号的 SHA-256 前 32 位十六进制摘要。缺失字段显示为 -。视频提交按 attempt 关联出口日志，task 为厂商标识、零字节与完整任务号拼接后的 SHA-256 前 32 位十六进制摘要。Router 未传入请求号时用签名查询键关联。

仅对配置 PluginModels 的路由开放元数据接口。Router 用线路令牌访问 /api/usage/token/ 获取名称，用独立的 New API 只读管理令牌访问 /api/log/。支持按单个 request_id 或时间区间查询消费日志，区间最长 31 天，每页 100 条，最多 200 页。厂商令牌名称必须唯一且稳定，外壳缓存名称 1 分钟。为 Router 对账使用独立线路和令牌，避免混入链上服务的费用。

服务间接口默认关闭，拒绝密封请求，沿用 Router 侧计费。此仓库的签名接口不会自动改变 Router 对 line 的验证分类，消费证明还需 Router 侧支持。这里只处理 HTTP 与 SSE，不包含 Realtime WebSocket。

## 上线前

按 PLAN.md 的用例核对双厂商、TLS、密文、流式结束、任务轮询、计费和缓存回收。供给线配置的 New API 与链上 Broker 不能同时对同一笔消费做上游结算。测试期间使用独立实例。回滚前撤下新路由、排空任务并保留签名查询窗口，再恢复原 Broker 的配置和镜像。

## 本地联测注意事项

参见 [测试环境](tests/local/README.md) 和 [实测记录](TEST_RESULTS.md)。固定版本 New API 的任务插件只能读取部分请求头。Shell 对相应插件通过受控的 Accept 参数传递本次尝试 ID，生成的插件恢复内部证明头，Egress 出站时移除内部标识。升级插件时需要一起重测。视频下载由 Shell 经私有 Unix socket 向 Egress 发起，使用已保存任务和受限 CDN 地址，不需要关闭 New API 的私网访问限制。部署模板把 New API 的 PostgreSQL 连接池限制为 40 个打开连接和 10 个空闲连接。多实例部署时按数据库总连接预算重新分配。

### 预留费用与证明保留

百炼和 Seedance 未指定时长时，外壳明确发送 5 秒，预留与缺时长回退采用相同参数，按 token 计价仍以实际用量为准。视频时长统一使用 seconds，JSON 可用数字或数字字符串，multipart 使用文本字段。拒绝额外的 duration、frames 及对应的 metadata 字段。轮询记录保留时间自动取 retentionTTL 和 VideoReadySeconds 之间的较大值，以便恢复已结算任务的证明。聊天通配定价仍需在 Vendors 下列出允许的具体模型。TeeTLS 在缺少对应签名时不提供 Quote，其他入口沿用原有规则。

插件目录仅发布已配置的语音或聊天入口。Router 通过 openai 发现聊天，需同时配置 /chat/completions 和 /responses、由 New API 声明两种能力，并启用 Router 的 Features.ResponsesAPI.Enabled，才能自动发现 Responses。单独配置 /responses 仍允许已授权的直接调用。

### 对账与账号隔离

TeeTLS 的请求记录、钱包日报和小时对账按出口检查的厂商模型名归集，包含 Seedance 名称映射和 HappyHorse 输入变体。公开模型仍决定路由和单价。变更映射前须排空任务。CONFIG_DIR 下同一厂商共享原生令牌。若需每个实例直接核对独立账单，分别部署独立的 Shell、渠道和厂商密钥。共享账号时按实际厂商账号、时区、账期汇总所有相关实例的小时对账，同一实例只计一次，按厂商模型、单位、费率档和白名单维度求和。另计使用同一厂商账号的供给线和其他调用，单实例报告只代表该实例份额。

同一 Provider 的相同 Origin 只能声明一个身份。示例中的多个 TokenHub 渠道共享 Origin，按需选择一个或分别部署，不要直接把这些身份并入同一份上游声明。

明文 SSE 转发或证明失败后，仍可写入时发送 stream_unverified 错误事件，不发送成功终止事件。密封流不混入明文错误，客户端按缺少认证终止帧判定截断。视频文件下载保留 Range，受 TimeoutSeconds 限制，文件本身不提供签名。Shell 健康检查等待证据 socket 的 GET /stats 返回有效计数且 Shell 端口可连接后再启动依赖服务。
