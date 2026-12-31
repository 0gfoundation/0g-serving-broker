# TeeTLS · 独立 Supply Line

受管 Egress 启动前必须在镜像内的 line.json 配置 `VendorRegistry` 并授权所有启用的厂商地址。见[厂商白名单合约、部署和本地测试](contracts/README.md)。

本分支从 Broker 主干提取 TeeTLS，提供一个 Base URL。Shell 直接初始化 Phala dstack、TEE 签名和 HPKE，按模型别名和请求路径分发。没有 Provider 钱包、InferenceServing 注册、链上 ACK、用户余额、Broker MySQL、Event 或 Controller 的启动依赖。Shell 的入口程序不提供模拟 TEE 开关。本地测试使用独立的测试二进制。

```text
可信调用方 → Shell :3080 → 原版 New API → Egress :8080 → HTTPS 厂商
                │               │            │
                ├── dstack       PostgreSQL   │
                └── 证据 socket ──────────────┘
```

运维入口见[运行时管理接口使用指南](ADMIN.md)，涵盖渠道和模型管理、换 Key、调价、Router 生效验证和失败恢复。蓝绿发布另见[排空接口及停机检查](deploy/managed/README.md#蓝绿发布和排空)。

## 当前发布范围

只开放同步请求和流式响应。切换 CVM 前停止向旧实例分配新请求，等现有连接结束、证明获取和计费对账完成，再下线旧实例。新版本不接管旧实例上的历史任务。

- 配置检查与 Shell 启动均拒绝视频路由、异步图片端点、视频适配参数和任务目录。不要配置 `Line.JobsDirectory`、`Line.MaxJobs`、`TaskDirectory` 或 `MaxVideoTasks`。没有运行时开关。
- 目录不发布视频端点或 `async_images`。直接访问 `/v1/videos`、`/v1/async/*` 及其查询下载接口返回 404。同步请求不允许开启 `async` 或 Responses 的 `background`。图片渲染参数 `background` 保持可用。
- 受管部署的 bootstrap 仍保留原有卷和密钥布局。正式 Shell 不启动任务引擎。测试二进制单独覆盖保留的异步实现。

## 单一入口与信任边界

- [line.go](line.go) 只接受配置的模型和操作组合。与 Standard 一样使用 `Authorization: Bearer <线路令牌>` 和 JSON 或 multipart 中的 `model`。两个上游同名时示例为 `glm-5.2@aliyun` 和 `glm-5.2@zhipu`。允许唯一的裸模型名。存在 `X-0G-Upstream` 时必须匹配，不能用它覆盖路由。服务类型由 URL 路径决定。
- New API 按原始别名选渠道并映射真实模型，Egress 核对实际渠道、路径、模型、证书和尝试 ID。每个别名只配置一个渠道。配置程序将 RetryTimes 置零并回读；该选项本身不验证渠道映射。
- 允许转换的 Chat Completions 路由信任同一 CVM 中的 New API 处理消息、工具和响应。Shell 与 Egress 分别检查请求和响应结构、流式结束标记，不再比较转换前后的消息、工具和 choices 摘要。对外请求和响应签名仍然有效，但无法据此发现转换时字段丢失或内容被替换。禁止转换的路由仍逐字节核对请求和响应摘要。
- New API rc.45 转换 Chat Completions 时会丢弃工具定义上的 `cache_control`。因此 `/v1/chat/completions` 明文和密封请求只要包含 `tools[].cache_control`（包括 `null`），Shell 就会在转发前返回 HTTP 400 和 `unsupported_tool_cache_control`。此检查不适用于消息内容块、函数参数定义或 `/v1/messages`。
- Egress 按字段检测流式响应中的厂商密钥。若某个字段末尾疑似密钥前缀，最多再等待本次请求的密钥长度的解码后增量字节，原始暂存数据上限为 1 MiB。其他字段交错输出时，可能先放行部分前缀。即使超过等待窗口，后续同字段拼出完整密钥时仍会拦截该帧并中止流。
- Egress 到厂商使用 HTTP/1.1 长连接，禁止自动回放推理请求体。断连时上游可能已经处理请求，调用方不能据此判断是否已计费。
- 同步密封请求（含流式）必须在密文中携带 `_teetls_route` 对象，`vendor` 为 Gateway 选定的公开厂商身份。Shell 解密后移除该字段，在调用 New API 前检查身份。缺失、格式错误或只在明文中提供时返回 400，厂商不匹配时返回 403。相同公开身份下的不同渠道不作区分。启用前需配套升级 Gateway，普通非密封请求不受影响。
- 线路密钥只给可信调用系统。**同一令牌代表一个租户**，可使用这一线路的模型。用户级鉴权、任务归属、余额、扣费与重试由接入方负责。不要将线路密钥分发给终端用户。独立测试使用合成数据。
- Router 为显式启用 `tee_enabled` 的线路分配 0x00000001 前缀。Gateway 需要验证 Quote、响应签名和路由证明。多厂商密封线路使用 `模型@厂商` 别名，避免缺失厂商标识。

| 接口 | 凭据与处理 |
| --- | --- |
| GET `/v1/models`、`/api/usage/token/` | 线路令牌，返回允许的模型和线路计量名称 |
| GET `/api/pricing` | 兼容 Standard 的匿名读取，过滤厂商、分组和端点。不要在价格描述或标签里放秘密 |
| GET `/api/log/` | 独立只读入口令牌，限定本线路的消费日志查询 |
| POST `/v1/chat/completions`、`/v1/messages`、`/v1/responses` | 支持普通和 SSE。密封协议覆盖 Chat 与 Messages |
| POST `/v1/embeddings`、`/v1/audio/transcriptions`、`/v1/audio/speech` | 向量、转写、语音合成。支持密封向量和协议定义的 JSON 转写请求。非标准语音端点需要在 New API 的 supported_endpoint 中声明 POST 方法，路径与本地 PluginPaths 精确一致才会发布 |
| POST `/v1/images/generations`、`/v1/images/edits` | 同步图像请求。密封图片仅支持生成 |
| POST `/v1/decisions` | 支持密封 state 和 questions。需有实际提供该操作的 New API 渠道或插件和上游 |
| GET `/v1/quote?legacy=false`、`/v1/e2ee/pubkey` | 只读身份信息。独立验证 Quote 签名、DCAP、部署身份、度量值和公钥绑定。历史兼容参数 legacy 缺省为 true |
| GET `/v1/signature/{key}` | 凭 ZG-Res-Key 匿名查询。普通响应为四段路由证明 `zg-sig-v1/teetls-route:requestHash:responseHash:vendor`，密封响应校验主签名和 routing_proof，两者必须绑定相同的密文摘要 |

普通证据在内存中一次性领取，默认 4096 个槽，完成后保留 30 秒。已发布的普通签名默认缓存 20 分钟。证书指纹仅用于 CVM 内部检查，不对外签发。它只能证明受信程序连接的直接 HTTPS 服务。配置中转站时不能推断其后端真实模型。

## 保留的异步实现（仅供回归测试）

以下任务生命周期仅适用于原异步实现，当前发布版本不会创建或恢复这些任务。

[任务管理](line_jobs.go) 通过独立的 AES-GCM 加密目录保存任务。Shell 和 Egress 单副本运行，不能多进程共享同一写入目录。按 24 小时任务量设置 MaxJobs 和 MaxVideoTasks，另外按返回图片尺寸规划磁盘。普通请求无需这些文件。

- 视频由 New API 查询厂商状态，Shell 后台读取 New API 的状态。Egress 只保留成功终态证据，Shell 将终态 JSON 和签名原子落盘后 ACK。创建和终态使用同一签名查询键。以完成状态返回的签名为准，证明覆盖终态 JSON，不覆盖 MP4。下载通过私有 socket，支持受限 CDN 或同源 Bearer 下载。启用 Auth 时同源下载复用该厂商的出口凭证。未配置 Auth 时后者需要 Egress 只读挂载 `/run/secrets/teetls-video-{vendor}`。服务可转发 Range，实际返回 200 或 206 取决于厂商。
- 异步图片在 Shell 内受限并发，接收后先写入进行中状态。完成后保存结果和证明。进程中断时未完成的图片任务在启动后标记失败，不自动重发付费请求。普通异步图片的响应摘要取轮询结果中 data 的原始 JSON 字节。
- 收到厂商成功回包之前、登记任务或落盘失败时，可能已经发生上游消费。通过 X-Oneapi-Request-Id 和专用只读接口核账。任务过期后回收文件，常规签名缓存不跨重启。变更签名者、线路凭据、渠道地址或任务密钥之前先排空任务，保留原密钥用于恢复。

### 故障恢复与对账

视频和异步图片各有 8 个工作槽。视频终态证据默认保留 1 小时，可通过 VideoReadySeconds 调整。若终态证据已不可恢复，轮询返回 failed 和 video_proof_unavailable，禁止下载或使用创建签名代替终态签名。ACK 成功后同步更新本地加密文件。

图片落盘失败时，原工作槽保留结果并以退避方式重试写入，直到写入成功、任务过期或进程退出。查询返回 503 和 checkpoint_pending。仅重试查询，不重新提交图片。若进程在此期间退出，未持久化的结果和请求 ID 可能丢失。

## 同步请求错误处理

同步请求的上游错误以脱敏 JSON 和状态码返回。若 New API 提供有效的 X-Oneapi-Request-Id，验证失败时也保留它。upstream_response_received 表示是否已收到 New API 的响应，无法据此判断厂商是否扣款。对账后再决定是否重试。

## 独立部署顺序

1. 参考 [line.example.json](deploy/line.example.json) 和 [line.channels.toml](deploy/line.channels.toml) 对齐 New API 分组、别名、模型映射、厂商路径及证据头。一个厂商有多种操作时，逐模型列出 Capabilities。旧版 routes.example.json、plugins.example.json、channels.media.toml 等保留用于旧协议适配器回归，不能直接作为独立入口配置。
   New API 可能将媒体模型默认发布为 `openai`。必须给模型配置与真实服务一致的 endpoints，例如 `{"audio-speech":"/v1/audio/speech"}`、`{"image-generation":"/v1/images/generations"}`。接入 Router 时，图片生成和编辑要分成两个模型名，例如 `studio-image@alpha` 和 `studio-image-edit@alpha`，各自配置价格、Capabilities、模型映射和端点。编辑模型只声明 `{"image-edit":"/v1/images/edits"}`。同一个别名同时声明两项时 Router 只导入编辑行。价格接口只发布 New API 与本地 Capabilities 的交集。同步后逐项核对 `/v1/models` 和 `/api/pricing`，勿以调用成功推断模型能被 Router 导入。
2. 发布流水线将该环境审核后的路由文件单独放到 `api/teetls/deploy/production/line.json`，从 api 目录执行 `docker build -f teetls/deploy/Dockerfile -t teetls-line .`。该目录由 Git 忽略。可用 `--build-arg ROUTES=teetls/deploy/production/<文件名>.json` 指定同目录文件。缺文件则构建失败。示例、联测目录和测试源码排除在构建上下文之外。只填写密钥变量名，秘密通过各环境的密钥管理系统注入。固定镜像摘要并记录最终部署清单和插件清单。
3. [compose.line.yaml](deploy/compose.line.yaml) 为独立栈。先启动 newapi-db 和 new-api，在内部网络完成 New API 初始化，配置令牌、单一分组、渠道、插件和价格，再启动 configure、egress、shell。首次启动前准备 PostgreSQL 密码、会话与加密密钥、配置管理员凭据、线路与只读凭据。配置接口与数据库均不发布宿主端口。将独立 HTTPS 入口接到 frontend 网络的 shell:3080，验证 New API 无法直接访问厂商，只有 Egress 可出站。
4. Shell 读取 TEETLS_LINE_TOKEN 和 TEETLS_READ_TOKEN（不同的随机值，各至少 32 字节），内部使用独立的 NEWAPI_LINE_TOKEN 和最小权限的 NEWAPI_READ_TOKEN。configure 单独使用 NEWAPI_ADMIN_USER 和 NEWAPI_ADMIN_TOKEN。语音按字符计量可配置 NEWAPI_TTS_RATIOS，具体费率根据实际报价设定。
5. 独立 Staging 先验证身份，再检查模型目录、价格、鉴权和错误厂商拒绝。随后用小额请求测试明文、密封、流式、媒体、重启和对账。核验实际打包配置和运行时差异后再决定是否接入 Router。不要用待验服务自己返回的度量值作为白名单。

## provider-ops 非链服务部署

新建 Staging CVM 使用[受管部署说明](deploy/managed/README.md)，包括 Owner 变量映射、自动初始化、镜像发布和密钥轮换。原有手动初始化流程不变。

## 本地验证

在 api/teetls 执行 `go test -race -count=1 -mod=readonly ./...` 和 `go vet -mod=readonly ./...`。入口测试在 [line_test.go](line_test.go)，对照协议测试在 [legacy_routes_test.go](legacy_routes_test.go)，后者不会编入运行程序。独立 Docker 联测见 [tests/local](tests/local/README.md)。

### Gateway 只读查询

证明查询不要求令牌。持有 ZG-Res-Key 的任何人都能在缓存有效期内读取签名、摘要、厂商身份，请避免在公开日志中记录查询 URL。

Router 的 server 和 worker 使用相同的 TeeTLS 线路名和 HTTPS 地址，聊天、图片生成、语音转写、向量和 Decisions 可在路由预览中声明密封能力。同步图片密封要求 b64_json，按实际交付的图片数填充 usage.output_images，并保留其他用量字段。确保配套 Gateway 能从 Router 的 Provider 接口发现线路，并能验证对应的受信度量。切换配置时等 worker 刷新模型后再放量。

### 加密线路的模型准入

- 每个专用模型别名只发布一种端点。Embedding 用 `embedding`，Decisions 用 `decisions`，均按输入 token 收费。Decisions 的输出倍率必须为零。渠道需要匹配实际协议和使用量字段。
- 语音转写用 `audio-transcription`。目前导入 New API 按次收费的模型，Router 发布 `input_unit=request`，一笔成功调用按一次结算。不要将每秒单价填为按次价格。

## 运行时管理（可选，仅受管同步 Chat Completions）

使用 `deploy/managed/render.py --enable-admin` 生成清单，由部署端仅向 Shell 注入独立的 `TEETLS_ADMIN_TOKEN`，至少 32 字节，建议用 32 字节安全随机数的十六进制编码。默认关闭。需先在镜像中配置 VendorRegistry，并让部署端支持新增的 Secret 和清单。管理路径和业务共用 Shell 端口，建议在入口限制管理来源。传递厂商 Key 前必须确认 TLS 终止点、代理和日志都在信任范围内，禁止记录 Authorization 和请求体。

管理请求使用 `Authorization: Bearer <TEETLS_ADMIN_TOKEN>`。先 GET 配置，再把响应的 ETag 原样放入写请求的 If-Match（含双引号）。成功写入后使用新 ETag。PUT 需提供完整记录，必须显式填写 enabled。停用请设置 enabled 为 false。运行时不支持 DELETE，清理和更换已有映射随部署完成。

| 方法和路径 | 用途 |
|---|---|
| GET /internal/config | 查看厂商、模型、价格、版本和未确认的价格。enabled 为管理设置，authorized 为 Shell 当前未过期的有效授权，registry 含渠道验证高度、区块时间、读取时间和截止时间。不会返回 Key。 |
| PUT /internal/vendors/{channel} | 新增时必须提供 api_key。已有渠道只可启停或单独换 Key，身份、地址、认证方式不可改。启停时省略 api_key。重新启用需 Egress 确认复用已有 Key 后才会生效。 |
| PUT /internal/models/{alias}@{identity} | 新增时指定渠道、上游模型、能力和价格。已有模型只可启停或单独调价。切换渠道、上游模型或能力时使用新别名。 |

运行时管理模式下，环境注入和接口传入的厂商 Key 均须为 16 至 8192 字节的可打印 ASCII 字符串，不含空格。禁用渠道和无已启用模型渠道的 Key 仅在内存中保留，重新启用时可复用。Egress 只用本次请求实际发送的 Key 检查响应头、JSON 和流式内容，其他渠道的 Key 不参与匹配。

受管配置与管理接口共用模型命名规则。公开别名为 `模型名@厂商身份`，模型名最长 100 字节，厂商身份最长 50 字节，包含 `@` 的完整别名还要满足 New API 的 128 字节上限。Router 需要在 models.yaml 中注册基础模型。若配置了 ModelSuffix，还要为后缀预留模型名长度。模型名须以英文字母或数字开头，其余允许英文字母、数字和 `._:/+-`，不允许 `..` 或 `//`，别名忽略大小写后不能重复。上游模型名最长 255 字节，还可包含 `@`，例如 `org/chat@v2`。同一渠道内的上游名不能再指向会被重映射的别名，包括已禁用模型。启动、预检和实际写入均拒绝链式和循环映射。

例如先 PUT `/internal/vendors/example-chat`，其中 origin 必须与链上授权完全一致，支持 bearer 和 x-api-key。

```json
{"identity":"example","origin":"https://example.invalid/v1","auth_type":"bearer","enabled":true,"api_key":"<provided-securely>"}
```

再 PUT `/internal/models/chat-v1@example`。可选能力为 tools、tool_choice（需同时声明 tools）、response_format。ratio 为输入倍率，completion 为相对于输入的输出倍率。受管 Chat 模型的 `ratio` 和 `ratio × completion` 均须为有限值且至少为 `2.5e-10`，防止 Router 按 15 位小数计算每 token 美元单价时舍入为零。启动检查和运行时更新使用相同规则。可选的[缓存和阶梯价格](ADMIN.md#缓存和阶梯价格)与 Standard 使用相同的价格标签。PUT 时带齐要保留的价格字段。

```json
{"channel":"example-chat","upstream_model":"chat","enabled":true,"pricing":{"ratio":1,"completion":3},"capabilities":["tools"]}
```

旧版受管 `Vendors` 静态配置中，声明缓存或阶梯价格的聊天模型也会在启动时核对公开报价。后续 New API 漏返回标签时，Shell 仍按 `pricing.json` 发布这些模型的价格。其他模型沿用原来的报价流程。

直接引用 Go 包的调用方请使用具名字段构造价格，例如 `RuntimePrice{Ratio: 1, Completion: &completion}`。新增的阶梯列表使 `RuntimePrice` 无法继续用作 map 键或直接用 `==` 比较。请按模型别名索引，用 `a.Equal(b)` 比较价格。旧版 JSON 格式仍可使用。

### 在线调价和故障处理

例如把上例的输入倍率调整为 1.2。使用最新 ETag 和同一个模型路径 PUT，保持其余字段不变。

```json
{"channel":"example-chat","upstream_model":"chat","enabled":true,"pricing":{"ratio":1.2,"completion":3},"capabilities":["tools"]}
```

- 调价预检 `?dry_run=true` 返回 `old_tags`、`new_tags` 和 `removed_fields`。删除已有缓存或阶梯规则时，普通 PUT 返回 409 和 `price_removal_confirmation_required`。请核对删除字段，确需删除时在正式 PUT 上单独加 `?confirm_price_removal=true`。详见[调价步骤](ADMIN.md#调价下架或恢复模型)。
- 调价独立提交，不用下架或等待冷却。仅更新该别名在 New API 中的价格选项和价格标签，回读一次公开的价格接口，不切换 Egress 路由，也不等待在途推理。Router 下一次成功同步后使用新价格。同步前以及跨越调价的请求可能出现价差，故障时延迟可能更长。
- Shell 按完整报价发布基础倍率和标签，调价过程中保留原配置价。若写入失败或回读不一致，管理请求返回 503 和 `price_unconfirmed`，不自动回滚、不暂停推理。**New API 内部可能只写入部分选项。** 若 New API 的公开倍率和标签已经完整匹配待确认目标，Shell 可展示目标价。连续失败时，若公开报价仍完整匹配上一次已观察到的目标价，Shell 继续展示该价格。其余情况回退到已确认的配置价。报价回退、跳过和恢复只在状态变化时按别名记录。
- 删除最后一个标签时，公开报价缺少标签不能证明删除成功。调价成功前，Shell 继续发布已确认的价格。没有已确认价格时，缺失标签不能作为取消折扣的证据。
- 日志记录模型、原配置价、原配置价是否已验证、目标价、版本和结果。重新 GET 配置获取新 ETag，`models[alias].pricing` 通常是上次确认值，若 `unverified_baseline[alias]` 为 true，则是尚未验证的启动基准价，`unconfirmed_prices[alias]` 是本次目标值。对照 `/api/pricing` 获取当前公开报价（仅已上架模型），再用期望值重新 PUT，确认成功后标记清除。公开报价可能存在缓存，不能替代实际消费记录。
- 启动时必须成功配置目录、价格选项和内部凭证。Configure 最多读取 3 次公开报价，按模型记录验证结果。静态模式要求全部验证成功。在线管理模式只把未通过的别名记入 `unconfirmed_prices` 和 `unverified_baseline`。后续读取公开报价时，Shell 自动确认同一配置版本中完整匹配且没有待处理调价的启动基准价。确认条件包括分组倍率、价格、能力与价格标签和在 teetls 或 all 分组下的 OpenAI 接口可见性。

### 路由更新和失败重试

- Shell 通过 Egress 私有 socket 查询固定的链上合约，负责启动准入、定期刷新和新增授权。新增厂商（包括禁用项）、换 Key 和重新启用厂商会查询最新 finalized 授权。查询或预检失败只拒绝此次修改。推理不逐次调用 RPC。定期刷新沿用[授权和 RPC 故障策略](contracts/README.md)。
- 启停由 Shell 控制，停用后从模型和价格列表隐藏并拒绝新请求。普通停用不撤销已接受请求。链上撤销会拦截已登记但尚未通过出站检查的请求。已发送的请求继续使用发送时的凭证检查响应。
- Egress 只维护渠道目标和凭证。运行时每次出站均需匹配 Shell 的一次性登记，包括启动会话、渠道、接口和上游模型。新增厂商不写 New API。更换 Key 不改变模型目录，不测试密钥是否真实有效。若返回 `key_update_unconfirmed`，新值可能已生效，重新 GET 后用相同目标 Key 重试。
- 新增模型时，Configure 只追加目标渠道的映射、模型元数据和该别名的价格。确认成功后 Shell 才发布。失败时返回 `catalog_update_failed`，已写入的部分仍留在 New API，Shell 不开放此别名，也不自动回滚其他配置。用同一别名和配置重试，避免同一渠道存在未完成的新增操作时继续追加其他模型。已有映射冲突时拒绝更新。
- 写操作串行执行，推理使用独立快照。配置的 ETag 与凭证进程会话相互独立。Shell 独立于白名单刷新每 5 秒探测 Egress 会话，单次探测超时 3 秒，临时读失败不会触发重启。
- Configure 在管理会话的访问令牌临近过期时使用内存中的 Cookie 续期，续期被拒绝后重新登录。调价和目录更新共用会话。遇到 401 会标记会话失效，下次管理操作再续期，不自动重放写请求。正常停止 Configure 时先等待正在处理的操作结束，再限时注销。强制终止、请求未及时结束或 New API 已离线时，旧会话可能保留至过期。
- 写请求可加 `?dry_run=true` 做参数和版本检查。厂商准入检查会查询链上授权，模型使用 Shell 的授权缓存。不会更新 New API、验证厂商 Key 有效性或发起推理。最多 100 个渠道、100 个模型，含禁用项。
- 模型路径中直接使用 `@`。编码为 `%40`、路径含 `..` 或重复发送 Content-Type 都会返回 400 和 `invalid_request`。
- 管理接口失败时返回 JSON 的 `error` 字段。400 包括 `invalid_model_or_price`、`model_mapping_conflict` 和 `model_alias_too_long`，401 表示令牌错误，412 表示版本不匹配，405 表示不支持的操作，409 表示未确认删除价格规则、更改不可变字段或混合提交启停与换 Key、调价，422 包括 `invalid_api_key_format` 和 `route_not_admitted`。503 包括 `registry_unavailable`、`catalog_update_failed`、`key_update_unconfirmed` 和 `price_unconfirmed`。超时后先重新 GET。
- 重启 Shell 会从环境变量和镜像配置恢复。Egress 单独重启丢失内存状态后 Shell 检测到启动会话丢失也会退出，由 Compose 重启。运行时 Key 不落盘。New API 在自己的数据库保存渠道映射、价格和历史用量，启动时重新同步生效目录。需要永久保留的配置必须同步更新部署源。
- 本地验证使用 `go test -race ./...`、`contracts/script/test-local.sh` 和 `tests/local/runtime.sh`。最后一项需要 Docker Compose、Python 3 与 PyYAML，工作区上级目录要能被 Docker 挂载。只使用隔离网络、临时数据库和模拟上游。
