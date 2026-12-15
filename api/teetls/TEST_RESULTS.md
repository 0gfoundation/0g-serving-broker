# TeeTLS 本地测试记录 · 2026-12-15

## 第五轮修复复测

基线为 883fb68b。Go 竞态、go vet、MySQL、Broker 集成和多实例回归通过。未使用真实厂商或 CVM。

- TestRoutedMediaSettlement 在同一钱包的同步和异步图片任务完成前执行实际结算筛选、统计和删除，只取走已完成请求。随后两笔请求分别按 1 张和 2 张完成，合计费用 9。验证账单缺失时事务回滚、65 分钟后先清理再登记视频、旧路径维持原有行为。
- TestRoutedAsyncWhitelistFailure、TestRoutedAsyncDataProof 验证白名单失败路径只记一次。TestRoutedVideoStorageBoundary 验证请求体和 Content-Type 的上界及超过上界的拒绝。
- TestPluginDestinations、TestRouterProof 验证 Host 和厂商匹配，跨域名推理、定价和签名访问被拒绝。

- 真实 New API、模拟 TLS 厂商的图片编辑申请 4 张、返回 1 张，原生账单为 2,000,000,000。重启 Shell 后 Hardhat 余额由 5,000,000,000,000,000,000 降至 4,999,999,998,000,000,000。

## 第四轮修复复测

基线为 0a99db39。以下为本地测试，未连接真实厂商或 CVM。

- TestPluginDestinations 检查未声明的厂商、身份和路径不符、额外实例及 modelPricing。此处只覆盖配置约束，不能证明真实 RTMR3 记录已生成。
- TestRoutedAsyncDataProof 覆盖含空白及特殊字符的异步图片签名和无效 JSON。TestRoutedPollDataBytes 单独经 Gin 轮询接口核对 data 字节。
- TestRoutedRegistrationAtomicReplay 使用 MySQL 检查登记失败时所有权和任务一起回滚、重放保留原费用、错误所有者被拒绝。TestRoutedVideoPending 覆盖持久化降级和双重失败。TestRegistrationRecovery 验证加密、容量、换错密钥、重启、按 Provider 隔离和失败重试。白名单模拟跨小时验证接收时间。
- TestEvidenceFullIsLocal 和 TestRoutedEvidenceCapacity 验证本地证据满时返回 503，未请求厂商，原生错误来源为 broker。
- 真实 New API 与模拟 MiniMax、百炼完成提交、重建 Egress、轮询、下载及 Router 验签。Hardhat 余额从 5,000,000,000,000,000,000 降至 4,999,999,955,000,000,000，共扣 45,000,000,000。数据库故障恢复通过单元和事务测试单独验证。Go 竞态、go vet、Broker 集成与多实例回归通过。

## 第三轮修复复测

基线为 5fa19033。使用真实 New API、模拟 TLS 厂商、MySQL 和本地 Hardhat。未使用真实厂商或 CVM。

- TestNewAPIReconcile 通过插件入口发送 101 笔请求，穿插一笔原生请求，逐笔核对分页日志的请求 ID 和费用，原生请求未混入插件账单。
- 聊天扣款 94,000,000,000，两笔视频扣款 45,000,000,000。重建 Egress 后可查询、下载并通过 Router 回放验证。
- TestLocalMediaBilling 暂停 Event 后核对 MySQL。12.5 秒按 13 秒入账 13,000,000,000，18 个输入 token 入账 18,000,000,000。编辑申请 4 张实际返回 1 张，入账 2,000,000,000。这三笔仅核对入账，未做链上结算。

## 第二轮规格修复复测

基线为 440ed334。Go 竞态回归、inference/integration_test 和 cmd/server 的 MySQL 集成回归、TeeTLS 与控制器 go vet 通过。

- TestVideoRetention 覆盖保留期下界，TestRejectShortEgressRetention 验证 Egress 保留期不足时不会调用厂商。TestLocalVideo 在提交后重建 Egress，MiniMax、百炼任务的查询和下载通过，Router 回放验证了两份证明。
- TestRoutedTerminalPublication 在写入结束帧时检查缓存，并模拟签名器故障，覆盖聊天、密封聊天、转写。TestLocalStreamPublished 通过原生 Broker 在首个 finish_reason 到达时查询签名，按客户端原始请求和完整响应复算摘要。首次联测发现自动添加 stream_options 会改变签名请求摘要，修正后复测通过。
- TestRoutedURLProof 覆盖同步和异步生成、编辑及白名单跨小时归属。TestRoutedChatRequestProof 验证角色重写前的原始请求绑定。用临时 Go overlay 分别撤销时间戳、图片响应选择、聊天结束帧暂存、转写结束帧暂存和聊天原始请求保存，五个变异均被检测到。
- 隔离环境使用真实 New API 和本地模拟 TLS 厂商。最终一轮 Hardhat 余额从 4,999,999,892,000,000,000 降至 4,999,999,798,000,000,000（五笔聊天），再降至 4,999,999,753,000,000,000（两笔视频）。起始余额已扣除排查期间的成功请求。证据错配未增加扣款。
- 未使用真实厂商或 CVM，未进行真实远程证明验收。

## 审查修复后的复测

本轮在 a33ce022 上修复，独立运行。下方为历史记录。

- Go 竞态测试通过，范围包括 TeeTLS、签名、配置、控制器、代理和处理器。inference/integration_test 及 cmd/server 的 integration 测试通过。TeeTLS 和控制器通过 go vet。
- 通过 Go overlay 分别关闭终止标记检查、计费模型检查、签名缓存容量检查、视频下载、ACK 幂等和请求证据匹配。未修改的测试基线通过，六项变异全部使对应测试失败。
- 本地 New API 1.0.0-rc.45 与模拟 HTTPS 厂商通过 100 并发聊天、50 并发 SSE、媒体和六条视频路由测试。令牌名、按请求查询和按时间分页查询通过。伪造跨令牌日志的拒绝测试使用模拟日志接口。
- Hardhat 链上四笔正常聊天（含密封请求）共扣 80,000,000,000，两笔视频共扣 45,000,000,000。Router 回放并验证两份视频证明。模拟证据错配时，流已输出部分内容，但没有成功终止标记、可查签名或额外结算。
- 本轮不含真实 CVM 远程证明和真实厂商。转换模式要求三组件及实际使用的插件、配置在同一可信边界内。

## providerHooks 解耦后的兼容性复测

本次以 Git 基线 `aa8c37e1` 与解耦后的工作区做对照，不包含旧 TeeTLS 兼容性承诺。下方「首次本地测试」记录属于前一轮，测试数量和账单不累加。

### 改动范围

- 共享 `inference` 不再导入 `teetls` 或 `teetls/profile`。Shell 持有自己的客户端、凭据及证据连接，通过 `server.Run` 给每个集中式服务的 `providerHooks` 加上可选上游适配器。启动时拒绝给 Standard、TeeML 和 SPML 安装适配器。保留原有 `noHooks` 和 `spmlHooks` 的请求、验证和结算方法。
- 普通异步图片任务重新使用服务级目标地址。多厂商价格、图片路由、终态凭据 ACK 和后台补签仅在专用路径使用。扩展配置由专用入口在进程启动时启用，并限定在 centralized 服务。常规模式保留原有未知字段告警。
- 测试在 [upstream_hooks_test.go](../inference/internal/ctrl/upstream_hooks_test.go) 和 [config_test.go](tests/local/config_test.go) 中覆盖实例隔离、原有结算钩子、异步目标地址和配置诊断。

### 本次验证结果

| 对照项 | 结果 |
|---|---|
| 不含 api/teetls 的独立源码副本 | go list 的依赖闭包没有 teetls。Linux AMD64 原版 Broker 编译成功 |
| common/tee 与 inference/... 的 race 回归 | 基线 1,260 个顶层通过，当前 1,262 个通过。逐项核对所有原有测试和子测试，2,501 个通过和 1 个跳过完全一致。新增 2 个顶层测试通过 |
| integration_test 与 cmd/server 的 integration 测试 | 两版均 53 个顶层通过，含子测试 89 个通过、1 个跳过。含真实 MySQL 和多实例独立计费 |
| 配置和异步目标地址差异 | 三种模式 × 单模型聊天、单模型图片、带独立目标的多模型聊天、带额外图片价格字段的多模型聊天。12 组输出与基线相同 |
| 专用 TeeTLS | 15 个本机顶层测试通过，7 个容器专用测试另行通过。包含真实 New API、模拟 HTTPS 上游、E2EE、100 并发、50 并发 SSE、6 个视频驱动和任务恢复 |
| Router 证明回放 | MiniMax 和百炼两份视频终态签名均通过。默认客户端拒绝 Docker 私网地址，在线请求未验收 |
| 静态检查 | 变更涉及的配置、Server、Ctrl、Proxy、Handler 和 TeeTLS 包通过 go vet，git diff --check 通过 |

差异测试在两份源码上用相同的临时 Go overlay 执行，捕获实际构造的出站 HTTP 目标，不连接外部厂商。在 TeeML 与 Standard 上，非图片服务异步任务的目的地址从错误的模型级目标恢复为服务级目标，额外的图片单价键仍按未知字段忽略。SPML 按原有规则拒绝多模型配置，两组拒绝结果也属于预期。

测试环境首次启动时 Event 早于 MySQL 建表，现改为先等待 Shell 监听。连续测试还曾触发 Broker 默认每用户突发额度，测试夹具将突发额度设为 16 后整组重跑，未修改生产限流。两轮聊天含密封请求各扣 80,000,000,000，视频两笔共扣 45,000,000,000，最终子账户余额从 5,000,000,000,000,000,000 变为 4,999,999,795,000,000,000。异常请求未扣费，9 条零费用记录尚在。

两版都跳过需外部网络的 TestScanLive、需实际验证器和 GPU 的 TestBrokerToVerifierToGPU。本轮没有真实 CVM、真实厂商或公网链测试。

## 首次本地测试

以 [测试计划](TEST_PLAN.md) 中的 L0、L1 为本次 P0、P1。下面是多轮测试汇总，覆盖核心路径。仍未执行的验收项单列在末尾。[复现步骤](tests/local/README.md)

环境为 macOS ARM64、Go 1.25、Docker + Colima 独立实例、Linux ARM64、MySQL 8、PostgreSQL 16、Hardhat 31337、New API 1.0.0-rc.45。镜像固定为 calciumion/new-api@sha256:6c63c7ee9cd5bf7880df3984e99dd3ef07992d7a97538cfb2719adf9d87bc3f9。基于 Broker aa8c37e1 的工作区改动，Router d54dc994，合约 4307967。9 个插件由本地代码生成，在隔离实例内激活并按源码 SHA-256 核对。未改动上游 New API、Router 或合约源码。

## 已执行结果

Go 统计以顶层用例为主，括号内包含子用例。重复跑同一个测试不累加。Docker 内专项与主机 race 分开执行。

| 测试组 | 通过 | 备注 |
|---|---:|---|
| TeeTLS 本地 race | 14（35） | 7 个需 Docker 的测试在容器内另跑。teetls 47.3%，internal/evidence 39.9%，cmd/configure 64.7% 语句覆盖率，不含容器。macOS 链接器 LC_DYSYMTAB 警告未阻断执行 |
| Broker 五包 race | 1059（2187） | common/tee、config、ctrl、proxy、handler。跳过 TestScanLive |
| Broker MySQL 集成 | 48（84） | Testcontainers。跳过 TestBrokerToVerifierToGPU |
| Router 两包定向回归 | 410（911） | supplyline、inference，筛选表达式见复现步骤 |
| Hardhat | 159 | 本地合约源码编译和测试 |
| 真实 New API 与模拟 HTTPS 厂商 | 3（19） | TestNewAPI、TestNewAPIMedia、TestNewAPIVideos |
| 真实 Shell + Event + New API + MySQL + 本地合约 | 4 | TestLocalBroker、TestLocalSealed、TestLocalRejected、TestLocalVideo |
| Router 验签器 | 1 | 4 份实际视频终态证明回放。默认 HTTP 客户端对 Docker 私网地址拒绝访问，未完成在线验签 |

### 证明与传输

- 两个同名 gpt-4o 上游，显式选 alpha、beta 和省略请求头分别命中 alpha、beta、alpha。独立重算五段证明，恢复签名地址，比对模拟厂商实际 TLS 叶证书。错误主机、过期、不受信证书、伪造指纹、重定向、错误模型、截断 SSE、重复领取和证据过期均有负例。
- 本机依次 1、10、50、100 并发，另跑 50 并发 SSE。容器真实 New API 跑 100 并发普通请求、50 并发 SSE。校验结果与每次请求匹配，活动证据槽归零。429、503 各一次原厂商调用，另一厂商零调用。缺认证、未充值、未知厂商或模型没有出站。
- 使用协议客户端和本地 Mock TEE 公钥密封请求，错误接收密钥返回 409，正确响应可解密。客户端重算密文绑定，验证主签名、嵌套路由签名、共同摘要和厂商指纹。此处客户端负责验证，Router 对密封请求不提供逐响应验签结论。
- 早期的 TestConversionBoundary 显示转换组件替换响应后仍可获得指纹。本轮已验证替换聊天 choices 会被拒绝。该模式必须信任 New API 和插件，叶证书无法独立证明厂商执行了哪个模型。
- 经真实 New API 跑 Chat、Messages、Responses、Embeddings、音频转写、二进制与 URL 合成、图像生成与编辑、HY 图像以及六个视频驱动。视频覆盖 tokenhub、tokenhub-minimax、minimax、seedance、bailian、tokenhub-pixverse 的提交、轮询、领取、ACK、下载。模拟上游使用真实 TLS 连接，CDN 用模拟域名上的独立路径。Egress 为测试进程内真实处理器，使用测试证书根和内网拨号器。
- 真实 Shell 视频联测覆盖 MiniMax 和百炼。第一轮正常运行，第二轮提交后关闭并重建 Egress 服务、换证书，从加密目录恢复，验签使用终态连接指纹。另一账户不能读取或下载，任务所有者改上游头不能切走。终态证明通过，ACK 后内存 receipt 清除，仍能下载。另有文件损坏、换密钥、重复领取、幂等 ACK 和模拟时间推进至 25 小时的单测。

### 链上对账

公开 Hardhat 测试账户充值 10，划拨 5 到同一 Broker 的 inference-v1.0 子账户。以下为合约最小单位，非真实支出。

| 项目 | 账单 | 费用 |
|---|---|---:|
| 明文聊天 | alpha 两次、beta 一次，每次输入 10、输出 2 | 54,000,000,000 |
| 密封聊天 | beta 一次，输入 10、输出 2 | 26,000,000,000 |
| 视频两轮 | 每轮 MiniMax 5 秒 × 4,000,000,000 和百炼 5 秒 × 5,000,000,000 | 90,000,000,000 |
| 合计 | 8 笔 | 170,000,000,000 |

初始 5,000,000,000,000,000,000，最终 4,999,999,830,000,000,000。Event 结算后 4 个视频任务均 completed，付费请求行清空。随后跑异常请求，等过一次强制结算，余额未变，仍有 4 条 fee=0 的占位行，未验证长期清理。此处核对 Broker 服务费，未接入 Router 用户钱包扣费。

## 测试发现与处理

1. New API 任务脚本不能直接读取自定义请求头。对应插件使用受控 Accept 参数携带尝试 ID，转换后 Egress 剥离内部字段。九个插件已激活，未修改 New API。
2. 视频下载经 New API 访问私网地址曾返回 502。改为 Shell 经私有 socket 访问 Egress 已绑定的任务下载路径，保留 New API 的私网防护。
3. 视频轮询叠加并发聊天曾触发 PostgreSQL 连接耗尽及 HTTP 500。测试和部署模板限制连接池为 40 打开、10 空闲，重新跑完整 New API 组通过。
4. 修正配置校验错误信息的兼容性。macOS 测试临时目录改为 /tmp，避免 Unix socket 路径过长。
5. 切换聊天到视频服务重新注册后，需要重新认可 TEE 签名者。未认可时真实 Broker 拒绝请求。测试脚本在服务注册完成后执行确认。

## 未覆盖或仅部分覆盖

- Router 全服务在线请求、用户钱包、主动切换和 Gateway 信任链。Router 默认会拒绝私网签名地址，测试用内存回放验证签名逻辑，没有改生产网络策略。
- 其余四个视频驱动及图像、语音等接口未逐个跑真实 Shell 到链上结算。未穷尽各厂商工具调用、流式、密封、异步、时长、分辨率和价格组合。
- 故障演练尚未覆盖每个写入窗口的 Shell 和数据库中断、进程同时崩溃、多实例、孤儿任务和完整补签重试。长期回收采用模拟时间。未做真实 24 小时浸泡、长视频压测、旧版性能对照或完整资源曲线。
- 无真实厂商调用、真实 CVM、TDX quote 或公网链交易。本记录不能作为生产上线验收。
