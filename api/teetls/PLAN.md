# TeeTLS 实施计划

目标是在一台 Phala dstack TDX CVM 内运行原版 New API、TeeTLS 外壳和出站代理。Router 选择厂商和处理跨厂商回退。每次尝试由外壳生成独立标识，代理从实际承载请求的 HTTPS 连接采证，外壳确认结果归属后签名。首个验收对象为两个厂商提供同一模型的同步聊天。随后按能力逐项开放流式、密封请求、语音、图像与视频。

## 1. 目录、进程和边界

所有新代码、部署样例和测试放在本目录。沿用 api/go.mod 的 Go 1.25、Gin、net/http、项目日志和现有 protocol 版本。一个镜像、两个入口、两个容器，证明查询走隔离的 Unix socket。保持同一 CVM 内一对一部署，避免跨副本读取证据。

| 计划路径 | 职责 |
|---|---|
| cmd/shell、internal/shell | 入口鉴权、请求 ID、密封协议、回包、签名查询 |
| cmd/egress、internal/egress | 厂商映射与出站 TLS、响应转发、证据采集 |
| internal/evidence | 单次凭据协议、并发状态机、容量与回收 |
| internal/identity、internal/proof | TeeService 生命周期、quote、签名与证明缓存 |
| internal/sealed | 请求解密、响应加密、流式绑定与错误映射 |
| internal/config、internal/newapi | 受控配置、渠道模板、New API 接口和任务关联 |
| deploy、tests | Dockerfile、Compose、无密钥配置样例、固定镜像集成测试与故障用例 |

直接复用 ../common/tee 中的 NewTeeService、SyncQuote、GetQuote、GetQuoteSignature、Sign、ExtractTLSInfo、NormalizeCertFingerprint、FormatRoutingProofText，复用现有 0g-pc-e2ee/protocol 的 crypto、wire、proof。先核对导出函数签名、签名预哈希顺序和 quote 能力声明。../inference/internal/ctrl 对兄弟目录不可导入，参考其 e2ee.go、signing.go、chatbot.go 的编排和测试向量。若发现必须抽取的共享逻辑，单独评审，首版不移动已有文件。

## 2. P0 · 先冻结接入契约

- 分别出一张 Router 与 Gateway 接口对照表，记录方法、路径、认证、标识、签名序列化、错误码和超时。用现有消费者的真实请求样本做兼容测试。确认现行 Broker 的 /v1/proxy/*、/v1/models、/v1/quote?legacy=false、/v1/e2ee/pubkey、/v1/proxy/signature/{id}，包括查询参数和可见域名。
- 优先验证 Broker 兼容入口。复用原有 Provider 地址、链上服务注册、TEE signer 确认、鉴权与结算的可行接口。明确谁处理 Provider 注册与轮换、调用凭证、账户检查、用量与结算，逐项验证后才选择这条路径。不得仅模拟同名 URL 就声称兼容。确认外壳能接收原有 X-0G-Upstream，并在解密和 AAD 校验后映射内部模型别名。
- 若直接走 Router supply-line，需要另行协调 Router 与 Gateway。当前 line 地址按名称合成、验证器返回无判定，Gateway 的链上校验需要真实认可的 signer。确定可信身份来源、密钥轮换、proof ID 和验证语义。早期 VerifyOffChain 原型只可作为接口参考。不得通过关闭 quote 或 signer 验证来接入。未完成前仅做隔离环境验证，不发布 verified 或 E2EE 能力。
- 选择唯一计费路径。用户扣费由 Router 负责。复用 Broker 接入时对齐 Compute 上游费用记录、去重及结算。走 line 时复用 New API usage、日志及任务计价，明确保留 X-Oneapi-Request-Id 与任务 ID。禁止两条路径对同一笔费用重复结算。
- 固定 New API 镜像及其摘要，起点为 0g-router/supply-lines/newapi/docker-compose.yml 所列 rc.45。用两台模拟 HTTPS 厂商先确认渠道路径、header_override、模型重写、禁止重试以及流结束行为。插件逐个实测。记录受支持 endpoint 白名单，未通过的路径不对外开放。

退出条件：两个模拟上游的选择、请求 ID、鉴权、计费责任和签名查询 ID 可追踪。明确现有仓库内能完成的功能与需要其他团队配合的接口。如果接入身份未定，P1–P3 可继续使用模拟 Router，P4 线上联调受阻。

## 3. P1 · 原版 New API 与隔离网络

1. Compose 分入口、New API、出站和证据网络。外部推理只进外壳，New API 的厂商流量只允许通过 egress。数据库、管理端、缓存和证据端口仅供指定组件访问。dstack 密钥接口仅授予必要的身份组件。限定配置下发来源，约束后台修改渠道、插件和模型映射。固定镜像 digest、插件和安全相关配置版本，核对哪些运行时参数未被 Compose 度量覆盖。
2. 每个厂商独立渠道和固定本地入口，如 http://egress:8080/aliyun/v1。按适配器实测拼接路径。模型别名 model@identity 仅映射到一个渠道。禁止同一别名落到多个厂商。确认插件允许的 host、内部地址校验、模型映射和认证格式。禁止凭客户端输入指定任意目标 URL。
3. 专用 New API 实例设置系统选项 RetryTimes=0，启动后回读并模拟 429、5xx、断连验证。检查插件自带重试、重定向、缓存命中和其他额外出站请求。按 endpoint 明确允许的调用次数。Router 的每次重试重新经过外壳并生成新 ID。
4. 外壳覆盖外部同名头，生成至少 128 位随机 attempt_id。渠道配置 header_override = { "X-0G-Proof-Request-Id" = "{client_header:X-0G-Proof-Request-Id}" }。代理收到后校验并剥离内部头。只转发明确允许的厂商请求头。厂商密钥归属按线路隔离。对插件任务使用 requestHeaders、publicTaskId 或已有任务映射，不能可靠带回标识的路径先关闭。

## 4. P2 · 出站代理与内存证据

- 外壳在发给 New API 前经本地 socket 调用 Reserve，登记 attempt_id、期望厂商、模型、操作与截止时间。代理按固定入口选择厂商 URL 和主机名，验证允许的方法、路径和实际发送的厂商模型。按目标隔离连接池。开启标准 TLS 证书链及主机名校验，使用真实响应的 resp.TLS 提取叶证书 SHA-256 和目标主机，禁用自动跨域重定向。连接复用按每个响应取证。
- 通过证据状态机 reserved → in_flight → ready → taken。普通单次请求只允许一次领取和一次完成。未知、冲突、重复、过期、取消、无证书或对端不符，拒绝签发。禁止用同 ID 最后一条记录覆盖前一条。先完成证据再向 New API 送出响应结束信号，处理 Content-Length、空体、SSE、取消和先后顺序竞争。
- 内存记录保留 ID、厂商、域名、实际模型、证书指纹、出站请求与响应哈希、状态及时间。流式增量哈希，不存响应正文、密钥或完整证书。用 Go map + 锁实现原子 Take 并删除。未完成时允许用 context 限时等待，成功消费后释放。外壳请求结束时 Cancel 未用记录。Take 结果传输失败则该次证明不可用，禁止复用其他记录。
- 为进行中请求设硬截止时间，完成未取走记录单设 TTL。初始建议完成后 30 秒、每 5 秒扫过期项，按压测调整。限制条目数、字段长度、总占用和等待者数量，达到上限先拒绝新 Reserve，返回可重试的繁忙错误。容量按峰值请求速率 × 最长保留时间和单条实际内存估算。测试空闲回收、进程重启、并发 Take、超时和长流。此处没有 SQLite 依赖。
- 代理和外壳须共同受度量，校验实际出站与入口请求的对应关系。对透传格式比对确定的字节或规范化摘要。对协议转换定义允许的模型映射、字段和响应转换，并将转换组件和配置纳入信任校验。仅有 ID 与真实指纹无法证明最终回包来自该连接。对无法建立关联的转换不签可信证明。

## 5. P3 · 外壳身份与逐请求签名

- 复用 common/tee/tee.go 和 phala.go，启动建立 signer 与 X25519 密钥，调用 SyncQuote 获取 dstack TDX quote。按现有客户端支持 legacy 和 §4.2 版，返回原始 quote 字节及匹配的 ZG-Quote-Signature。新版 report_data 绑定加密公钥、signer 和版本。v2 状态证明只有在真实生成并被要求时开放。对照现有能力声明，未实现的 resp-bind 等能力不得宣告。Phala CPU 实例不声明 GPU 推理证明。
- 验证方核验 TDX、OS 度量、启动事件及 Compose、允许的签名者和密钥绑定。明确入口 TLS 证书证明、Provider quote、厂商 TLS 路由证明三种用途。本版本只支持重启轮换。先摘流，排空请求和任务并保留证明查询窗口，再重启并核验新 quote、密钥绑定和链上 signer，确认后恢复流量。密钥发生变化时，客户端遇到旧 key_id 的 409 需重新验证身份并加密。
- 同步模式先完整检查上游成功、身份与证据，外壳按兼容格式签署请求摘要、响应摘要、centralized、实际厂商、叶证书指纹。普通路径以外壳边界约定的字节为准，流式使用与旧 Broker 一致的帧规则。记录并区分外壳 attempt_id、Router request ID、New API request ID、响应 chatID 和任务 ID。对外查询使用消费者已知的标识，避免并发或跨请求误取。
- 已签证明独立有界 TTL 缓存，允许 Router 或 Gateway 重查。完成证明发布后再结束响应。流式已输出时出现故障，用协议允许的错误结束并标记未验证，禁止成功签名。明确已有五段格式不单独绑定随机 ID，若需要强防重放，应另定兼容版本与验方联调。

## 6. P4 · E2EE 与 Gateway

1. 参考 ../inference/internal/ctrl/e2ee.go，复用 protocol 的 HPKE、AAD、wire 和 proof。先核对 signer、版本、key_id、模型等绑定字段，再在 CVM 内打开敏感字段，随后才做模型与厂商转换。非法密封请求拒绝，禁止静默改发明文。
2. 在外壳用客户端临时密钥封装回包，保留协议需要的用量字段。密封响应主签名使用 §8 真实密文绑定，嵌套 routing_proof 复用该绑定的两个摘要，TLS 证据来自同一次出站。流式覆盖序号、结束、取消、截断和篡改。分别验证密文主签名和厂商证明，清楚记录现有消费端实际检查范围。
3. 在真实测试 CVM 上验证 Gateway 预览候选、quote、允许的部署、signer、封装、直接取签名、解密和密钥轮换。验证 required 模式失败时不降级。检查 Router 可见元数据和日志中无明文。Gateway 能验证密文绑定与 Gateway 能验证嵌套路由证明分别验收。

## 7. P5 · 分 endpoint 扩展

| 顺序 | 范围 | 必测项 |
|---|---|---|
| 1 | Chat Completions、Messages | 同步、SSE、工具调用、双厂商、普通与密封回包、实际计费 |
| 2 | Embeddings、语音转写 | 批量、multipart、音频时长、模型映射、回包证明 |
| 3 | TTS、图像生成及编辑 | 二进制、JSON、同步与任务插件；核对字符、张数、任务计价与下载 |
| 4 | 异步视频和图像 | 提交、查询、下载、超时、重启、取消、任务所有权、费用幂等 |
| 5 | Responses、Realtime 或其他协议 | 先调查各自的 WebSocket、会话和签名语义，独立列为后续范围 |

每个 endpoint 独立登记是否支持密封，未有协议时仅提供核验通过的普通路径。异步以已有 New API 任务记录保存归属，每一跳用独立 attempt_id。提交、轮询与 CDN 下载分别标识，避免用下载证书覆盖推理 API 证书。若要跨重启提供整任务证明，单独设计持久化已签收据或可验证的任务关联，原始指纹缓存继续限时保留。没有证据时明确不可验证。

## 8. P6 · 验收、上线和回滚

- 从 api/ 执行 go test -race ./teetls/...，并以旧 Broker 的签名、quote、E2EE 测试向量做互操作验证。Compose 回归固定 New API 镜像，覆盖厂商 A 失败、Router 重试 B，两个并发相同请求、同连接复用、证书轮换、重复 ID 和无效证据。验证同厂商模型替换、跨请求交换响应或绕开受控出口时无法得到合格证明。
- 长流和并发压测测量首字延迟、证据等待、缓存峰值、过期和拒绝数、签名与 quote 失败率。日志避免记录密钥、明文与音频数据。验证重启后失效记录不污染新请求。对比旧路径每请求计费和归因。
- 仅在独立测试线路启用，先单模型双厂商，再逐个 endpoint 开放。发布前核对镜像与部署度量、Gateway 信任记录、模型目录、真实请求证明及账单。若异常则撤下新线路、保留在途任务与签名查询、恢复旧 Broker 路由。New API 每次升级重跑同一套准入测试。

## 9. 代码参考

- Broker 身份和取证见 [TeeService](../common/tee/tee.go)、[Phala](../common/tee/phala.go)、[TLS](../common/tee/tls.go)、[Quote handler](../inference/internal/handler/quote.go)。
- 回包绑定和 Sidecar 见 [签名](../inference/internal/ctrl/signing.go)、[E2EE](../inference/internal/ctrl/e2ee.go)、[已有设计](../../docs/design/sidecar-routing-proof.md)。
- 相邻仓库对接关注 0g-router/backend/pkg/supplyline/dispatch.go、0g-router/supply-lines/newapi/、0g-pc-e2ee/client/route/route.go、0g-pc-e2ee/protocol/SPEC.md 和 provider-deploy/GATEWAY.md。

## 10. 依赖影响范围（depended-on）

路径相对 api/。升级依赖时核对下列行为，尤其是未安装路由适配器的实例。

| 依赖文件或入口 | 必须保持的契约 | 回归验证 |
|---|---|---|
| inference/internal/ctrl/providerhooks.go、inference/cmd/server/instance.go | 只有集中式 Shell 注入上游，保留原鉴权和结算钩子 | upstream_hooks_test.go、多实例 integration |
| common/tee/tee.go、phala.go、tls.go、inference/internal/handler/quote.go | 同一 signer、quote 和密钥绑定，真实连接叶证书 | common/tee 测试，部署后核验 CVM quote |
| inference/internal/ctrl/e2ee.go、signing.go、chatbot.go、speech_to_text.go | 密文绑定与嵌套证明一致，路由流结束前可查证明 | routed_response_test.go、TestLocalStreamPublished |
| inference/config/model_pricing.go、inference/internal/ctrl/proxy.go | 实际厂商、模型、单价和指标一致 | config 测试、TestLocalBroker |
| inference/internal/ctrl/async.go、inference/internal/handler/async.go、inference/internal/ctrl/reconciliation.go | URL 图片签名覆盖可见结果，白名单按提交小时统计 | TestRoutedURLProof |
| teetls/cmd/shell/main.go、inference/config/model_pricing.go、controller/internal/ctrl/upstream_set.go | 插件目标身份和地址必须出现在对应 Host 的 Provider 上游集合 | TestPluginDestinations、TestRouterProof |
| teetls/registration.go、inference/internal/db/video_poll_job.go | 视频登记事务及按 Provider 加密恢复，不覆盖已结算金额 | TestRegistrationRecovery、TestRoutedRegistrationAtomicReplay |
| inference/internal/db/request.go、async_job.go、inference/internal/ctrl/proxy.go | 图片交付前不结算，待恢复的视频占位行受保护，视频请求不超过持久化容量 | TestRoutedMediaSettlement、TestRoutedVideoStorageBoundary |
| inference/internal/ctrl/video_poll.go、inference/internal/db/video_poll_job.go、video_job_owner.go | 按所有权恢复，计费幂等，签名后 ACK | TestVideoRetention、TestCheckpoint、TestLocalVideo |
| teetls/internal/evidence/store.go、teetls/video_receipt.go、teetls/task_store.go | 单次领取，保留期覆盖结算，恢复不串任务 | TestRejectShortEgressRetention、TestProofRecoverySocket |
| 0g-router/backend/pkg/supplyline/consume_log.go、pkg/contract、New API 任务插件 | 令牌隔离、分页查询、五段签名、任务 ID 和终态字段 | TestNewAPIReconcile、TestLocalProof、TestNewAPIVideos |
| 0g-router/backend/pkg/contract/provider_lister.go | 多厂商图片按 pricing.image 准入，旧 Router 需要 deploy/router-image-pricing.patch | TestFanOutModels_PerImage |
