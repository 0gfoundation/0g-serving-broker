# TeeTLS 本地测试代码覆盖范围

基线为 `901a76c7`。本文回答仓库有哪些测试、如何触发、各自能说明什么。部署与参数见[实现说明](implementation.md)，真实上游结果见 [Dev CVM 实测](cvm-tests.md)。

**本地测试分三层。** 常规 Go 测试用进程内服务验证每个模块，Docker 联测让真实 New API 和 Broker 进程对接模拟 TLS 厂商，数据库与合约测试核对费用和恢复行为。普通 `go test` 成功不代表 Docker 依赖和测试链已经启动。详细启动、链初始化、切换服务和清理顺序见[联测操作手册](../tests/local/README.md)。

## 1. 不依赖真实厂商的 Go 测试

| 关注点 | 主要测试入口 | 检查内容 |
| --- | --- | --- |
| 服务与配置 | [media_test.go](../media_test.go)、[config_test.go](../tests/local/config_test.go)、[Shell 测试](../cmd/shell/main_test.go) | 示例配置、非法 Origin、服务类型与操作匹配、非 centralized 配置限制、插件目的地、视频首次轮询和保留期 |
| 启动与计价 | [configure](../cmd/configure/main_test.go)、[speech_test.go](../cmd/configure/speech_test.go)、[healthprobe](../cmd/healthprobe/main_test.go) | 重试预算写入和回读、TTS 仅修改列出的模型、保留其他价格、重复配置、忽略写入或配置损坏时失败、就绪探针 |
| 证据生命周期 | [store_test.go](../internal/evidence/store_test.go)、[asset_test.go](../internal/evidence/asset_test.go) | 预留、完成、原子领取、取消、过期、容量和资源请求超时。并发消费同一份证据只能有一个成功者 |
| 协议与隔离 | [relay_test.go](../relay_test.go) 中的 TestTransport、TestConversionBoundary、TestConcurrentIdenticalRequests | 本地 HTTPS 证书、主机名及信任链、证书轮换、错误状态和跳转；并发相同内容、交换响应、模型不符、证据耗尽时不放行 |
| 签名与专用线路 | [signing_test.go](../signing_test.go) | 校验摘要和签名者、Host 与厂商授权、签名隔离、定价过滤、日志对账、缺失或失败证明 |
| SSE | [stream_end_test.go](../stream_end_test.go)、[signing_test.go](../signing_test.go) | 已有 finish 信息时兼容独立 `data: [DONE]` 仅以一个换行结束的回包。截断、伪终止、非法尾部及协议不匹配不能放出成功终止事件 |
| 图片和语音 | [媒体测试](../media_test.go)、[转发测试](../relay_test.go) | multipart 重编码、音频内容摘要、图片回包错误、受限资源地址和计量缺失；不评价识别或生成质量 |
| 视频输入和计费 | [video_receipt_test.go](../video_receipt_test.go)、[relay_test.go](../relay_test.go) | 模型和厂商选择、时长及分辨率、TokenHub、百炼、Seedance 计费字段、参数冲突、参考视频限制、额度和容量边界 |
| 视频恢复 | [registration_test.go](../registration_test.go)、[video_receipt_test.go](../video_receipt_test.go) | 任务登记恢复、加密检查点、终态证据领取与确认、错误绑定、保留时间不足和恢复 socket |
| 两种下载方式 | TestBoundVideoDownload 与 [video_content_test.go](../video_content_test.go) | CDN 不带授权。鉴权模式验证缺失或非法密钥、未完成/已过期任务、拒绝从 HTTP 插件入口下载、忽略终态外部链接、拒绝跳转、Range 与 206、错误 ID 和配置 |

从 `0g-serving-broker/api/teetls` 运行以下命令。需要仓库指定的 Go 工具链和本机回环端口。加 `-v` 可以看到跳过的用例。

```sh
go test -mod=readonly -race -count=1 -v ./...
go test -mod=readonly -race -count=1 ../inference/internal/ctrl ../inference/internal/proxy
go vet -mod=readonly ./...
```

新增同源下载插件另有 [Node.js 测试](../tests/local/openai-video.mjs)。它对生成后的驱动验证请求头、公开任务 ID、提交与查询路径、失败状态、计费秒数和输出字段。下面的命令需要相邻的 0g-router 仓库、Python 3 和 Node.js，不调用付费厂商。

```sh
out=$(mktemp -d)
python3 deploy/plugins.py ../../../0g-router/supply-lines/newapi/plugins "$out" --openai-video-model studio-video
node tests/local/openai-video.mjs "$out/openai-video.js"
```

## 2. Docker 隔离联测

[Compose](../tests/local/compose.yaml) 启动 New API、PostgreSQL、MySQL、Hardhat 节点与 runner。测试通过 [setup.py](../tests/local/setup.py) 配置渠道、插件和测试令牌，通过 [stack.py](../tests/local/stack.py) 启动 Shell 与 Event。TLS 上游由测试进程模拟，测试可控制证书、回包、错误码和并发次序。使用全新隔离项目和测试钱包，避免指向已有服务。

| 入口与额外条件 | 联测覆盖 |
| --- | --- |
| [TestNewAPI](../relay_test.go)，`TEETLS_P1=1` | 两个模拟上游，100 个普通和 50 个流式请求分批执行。验证路由、指纹归属、429/503 时无跨厂商回退 |
| [TestNewAPIMedia](../live_test.go)，同上 | Messages、Responses、embedding、TTS、图片生成、图片编辑及转写，覆盖原生入口和部分插件转换 |
| [TestNewAPIVideos](../live_test.go)，同上 | 六条驱动路径，包括 TokenHub Vidu、TokenHub MiniMax、原生 MiniMax H3、Seedance、百炼和 TokenHub PixVerse。六个驱动不等于六个独立真实厂商 |
| [TestNewAPIReconcile](../signing_test.go)，另需 `TEETLS_TEST_ADMIN` | 用隔离实例临时管理凭据验证消费日志和跨页对账。历史联测使用 101 条记录 |
| [TestLocalBroker、TestLocalSealed、TestLocalRejected](../broker_test.go)，`TEETLS_P1=1` | 真实 Broker HTTP 入口、测试钱包、普通和密封请求、签名查询及拒绝路径 |
| [TestLocalStreamEvidenceFailure、TestLocalStreamPublished](../broker_test.go)，同上 | 分别检查流末尾证据失效和成功发布。结合账单检查失败请求有没有被额外收费 |
| [TestLocalVideo](../broker_test.go)，视频配置和 `TEETLS_P1_VIDEO=1` | 在同一 Broker 上提交 MiniMax 和百炼任务；销毁并重建 Egress，保留任务目录，轮换模拟证书；跨用户读任务和下载被拒绝，核对终态签名、指纹和内容 |
| [TestLocalMediaBilling](../broker_test.go)，`TEETLS_P1=1` 及 `MEDIA_BILLING=speech` 或 `edit` | 分别切换转写和图片编辑实例，检查计量单位、实际用量与数据库账单。编辑样例申请 4 张、交付 1 张 |
| [TestLocalProof](../tests/local/router_test.go.txt)，Router Go overlay 和 `LOCAL_KEYS` | 使用测试链读取签名者，确认默认客户端拒绝直接访问内网，随后回放从本地 Shell 取得的签名给 Router 验证代码 |

`TestNewAPIVideos` 的六条路径不包含新加的 `openai` 下载驱动。后者由 Go 模拟 TLS、Node 插件测试及 Dev CVM 实际链路共同覆盖。两个 `.go.txt` 文件属于显式加载的测试源码，常规 Go 测试不会自动执行。

## 3. 共享组件、数据库与结算

- [上游钩子测试](../../inference/internal/ctrl/upstream_hooks_test.go) 检查不同实例的钩子彼此隔离。[响应测试](../../inference/internal/ctrl/routed_response_test.go) 覆盖终止事件、签名与证据容量、转写用量、图片签名失败、异步结果摘要和视频存储边界。
- [媒体数据库测试](../../inference/internal/db/routed_media_test.go) 覆盖未完成请求与结算筛选、事务回滚、延迟登记和旧路径。[视频预留测试](../../inference/internal/ctrl/video_reserve_test.go) 检查准入价格与预留。[转写集成测试](../../inference/internal/ctrl/routed_speech_integration_test.go) 检查 Whisper 纯文本计费。
- 数据库和带 `integration` 标签的套件可能需要 Docker、独立数据库或 Testcontainers。按[联测手册](../tests/local/README.md) 和各文件构建标签运行。只执行 `./...` 时，Go 不会遍历同级的 `../inference`。
- 集成核账需要额外查看 MySQL 的请求和视频任务、New API 消费记录、Hardhat 余额变化及 Event 结算后的正费用行。部分步骤是操作手册中的外部断言，单个 Go 用例通过无法替代核账。

## 如何解读结果

在 `901a76c7` 的干净工作区重跑了 TeeTLS、共享 ctrl 和 proxy 的常规竞态回归、TeeTLS 的 go vet 及生成后视频插件测试，均通过。完整隔离栈、旧版修复和多轮数据库联测有[历史记录](../TEST_RESULTS.md)，应按各自版本阅读，不能当作此提交重跑全部套件的报告。

本地可验证协议、隔离和计费规则。真实 TDX 硬件、dstack、Intel 证明材料和外部厂商协议需另测。当前测试也无法给出正式 Gateway 准入、主网真实扣款、长期容量或其他线上 Broker 全部行为不变的保证。
