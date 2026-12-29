# TeeTLS 非链服务

这里说明清单生成、变量映射、启动与排空。发布顺序、分工、PC Trust 登记及回退见[发布与日常运维](../../OPERATIONS.md)。

受管 Egress 启动前必须在镜像内的 line.json 配置 `VendorRegistry` 并授权所有启用的厂商地址。见[厂商白名单合约、部署和本地测试](../../contracts/README.md)。

本目录是生成 provider-deploy candidate 的源文件。旧的 compose.line.yaml 仍供已有的手动初始化环境使用。两种模式使用独立卷。不要把已运行的手动环境切到空的 bootstrap 卷。

当前版本只开放同步业务和流式响应。不要配置视频、异步图片、任务目录或任务容量。详见[发布范围](../../README.md#当前发布范围)。镜像构建时的 `configure check` 校验模型和价格。启动时 Egress 还要验证厂商授权。

需要在运行时新增渠道、换 Key、管理模型或调价时，生成清单前先确认 `--enable-admin` 和独立令牌的配置。操作示例及生效检查见[运行时管理接口使用指南](../../ADMIN.md)。

## Owner 映射

由 provider-ops 生成 TEETLS_UPSTREAMS。其余变量在 teetls 服务的策略中单独映射，按 Staging 环境独立管理。Phala 管理 token 只由 provider-ops 使用。不要将这些值提供给镜像构建、Git、开发机或本地测试。

| 变量名 | 注入目标 | 约束 |
| --- | --- | --- |
| TEETLS_UPSTREAMS | egress | Ops 生成的 schema 2 JSON。列入 cvm.yaml 的 secrets，无需单独映射 Secret |
| TEETLS_UPSTREAM_*_KEY | egress | 每个启用渠道单独绑定，变量名与 credential_alias 一致。staging 腾讯双渠道同值例外仅限 [Ops 批准的用途](https://github.com/0gfoundation/provider-deploy/blob/main/ops-service/README.md#staging-厂商启用投递和回滚) |
| TEETLS_LINE_TOKEN | shell | 对应 Router 的 `token`，用于推理和获取模型目录 |
| TEETLS_READ_TOKEN | shell | 对应 Router 的 `admin_token`，只读消费日志 |
| TEETLS_ADMIN_TOKEN | shell | 启用 `--enable-admin` 时提供，仅给有权限管理渠道、模型和价格的运维人员 |
| TEETLS_DRAIN_TOKEN | shell | 可选，仅授权运维人员排空和恢复实例，不分发给 Router 或 Gateway |

每个启用的 Token 使用至少 32 字节的独立随机值。不要把 ADMIN 交给 Router。Gateway 查询 Quote 和签名无需 Token。

**区分注入名和容器内变量名。** 生成器默认两者相同。staging v10 的 [cvm.yaml](https://github.com/0gfoundation/provider-deploy/blob/2a5e11ff9b2142c6d25206066131b0e965d8757c/candidates/teetls-staging-v10/cvm.yaml) 使用 `TEETLS_V4_LINE_TOKEN` 和 `TEETLS_V4_READ_TOKEN`。若 Owner 确认继续用这两个映射，需同步更改新清单的 secrets 列表和 Compose 右侧引用，保留左侧应用变量名及 secrets 顺序。已有实例只换值时保留原清单。

```yaml
# services.shell.environment
TEETLS_LINE_TOKEN: ${TEETLS_V4_LINE_TOKEN}
TEETLS_READ_TOKEN: ${TEETLS_V4_READ_TOKEN}
```

## 文本模型与厂商授权

### Ops 投递与启动

1. Ops 在新建或刷新时生成和 `GET /v1/services/teetls/upstreams?schema_version=2` 相同的[完整对象](upstreams.example.json)。CVM 不调用该接口。只向 Egress 注入一次 `TEETLS_UPSTREAMS`，每个渠道的 Key 单独注入。不要混入 v1 的 models、newapi_channel_type 或旧 0G PC Key。
2. Egress 校验 schema_version=2、正整数 version、service=teetls、scope=text-only-chat 和与本地 UpstreamEnvironment 匹配的环境。`status=candidate` 必须全禁用。实际投递使用 `status=active`，只为 `enabled=true` 的渠道配置凭据。仅接受 openai-chat、精确 /chat/completions 映射和 HTTPS origin。base_url 与 origin 同主机，origin 含实际版本路径。auth_type 支持 bearer 和 x-api-key。credential_alias 必须为渠道名转大写、连字符换下划线后加 TEETLS_UPSTREAM_ 前缀和 _KEY 后缀。禁用渠道不取 Key、不探测、不建路由。
3. 默认模式下，Egress 就绪后，Configure 和 Shell 通过内部 Unix socket 的 GET /catalog 获取模型配置摘要、有效渠道名和期望主机名摘要。仅 Egress 读取注入的厂商配置和密钥。Shell 使用 `zg-sig-v1/teetls-route` 标记签署请求摘要、响应摘要和公开 identity，并核对已验证连接的主机名摘要。叶证书指纹留在 CVM 内部，Gateway 验证路由签名和厂商标识。
4. 启用 [运行时管理](../../README.md#运行时管理可选仅受管同步-chat-completions) 后，Configure 常驻，只通过令牌卷上的私有 socket 接收目录和价格信息，无法访问 Egress 控制 socket。Shell 可读取渠道地址和认证方式，临时接收管理请求中的新 Key 并交给 Egress 在内存中保管。注入的厂商 Key 不返回 Shell。Shell 经 Egress 查询固定白名单合约。启动校验和目录初始化成功后才开放推理。
5. 需要长期保留变更时，按[日常操作](../../OPERATIONS.md#日常操作)区分部署源更新与原机刷新。

### 选择模型

[Staging 配置](../profiles/staging/line.json) 包含候选模型映射，[pricing.json](../profiles/staging/pricing.json) 只提供基础倍率，不含缓存和阶梯价。镜像里的候选条目数不代表实际启用数。以 Ops v2 启用集合和本地映射的交集为准。例如 v10 的镜像有 8 项映射，Ops 投递 6 个渠道，两项匿名映射不发布。下面是 line.json 的局部示例。

```json
{
  "UpstreamEnvironment": "staging",
  "ChatModels": {
    "example-chat": {"chat@vendor": "wire-name"},
    "example-other": {"other@vendor": "other-wire-name"}
  }
}
```

外层键默认是 channel。列在 `UniqueIdentities` 的键按 identity 唯一匹配，避免在公开镜像中披露匿名渠道对应关系。整个授权目录中有多个同 identity 渠道（包括禁用条目）时拒绝这种匹配，改用明确的 channel。每个渠道对应一个 identity，同一 identity 可以对应多个渠道。公开名为 模型@identity，全局唯一。每个公开名只能绑定一个渠道，不跨渠道回退。文件按模型选择渠道，Egress 取本地选择与启用授权的交集。只为交集中的渠道创建 New API Type 1 路由。以下是对应的 pricing.json 示例，数值仅用于说明。

```json
{
  "chat@vendor": {"Ratio": 1, "Completion": 2, "Capabilities": ["tools", "response_format"]},
  "other@vendor": {"Ratio": 2, "Completion": 3}
}
```

所有本地模型都要配置价格，包括暂未启用的模型。受管 Chat 的 Ratio 和 Completion 都必须大于 0。公开模型名、identity 和完整别名的长度上限分别为 100、50 和 128 字节。模型、渠道名和价格会随镜像公开，修改后重新构建发布。仅使用已验证兼容的文本渠道。不要同时声明 Vendors。

聊天模型可在 pricing.json 的 `Capabilities` 中声明 `tools`、`tool_choice` 和 `response_format`。省略时不声明额外能力。`tool_choice` 需同时声明 `tools`。Router 通过 New API 的 `cap:` 标签筛选模型，JSON Mode 与 JSON Schema 共用 `response_format`。按具体渠道的实际支持情况配置，标签不会改变厂商能力或计费倍率。

默认模式下 configure provision 检查已有模型的标签，发现不一致时拒绝启动。修改标签后请使用独立数据库进行蓝绿部署。启用 --enable-admin 后，configure manage 在 Shell 启动时按基准配置重新同步目录和标签。运行时仅能在新增模型时设置标签，重启恢复部署配置。

### 部署门槛

受管模式需要 Egress 能访问白名单合约的 HTTPS RPC。镜像发布前请在 line.json 填写真实 VendorRegistry 配置，详见[厂商白名单](../../contracts/README.md)。生成器默认不申请渠道密钥。获批时逐个指定 `--upstream-key TEETLS_UPSTREAM_EXAMPLE_CHAT_KEY`，只传变量名。初次联调建议用隔离环境和测试凭据，验收真实渠道时使用已获授权的小额请求。请核对目标环境的服务策略、渠道授权和 Secret 映射。

## 发布前准备

在 GitHub Actions 选择 **Publish TeeTLS image**，工作流只接受从 main 手动发起的构建，使用触发时的 main 提交。可选的 `expected_sha` 须与该提交的完整 40 位 SHA 一致。发布使用以下两个 profile。

| profile | 配置 |
| --- | --- |
| staging（默认） | 使用已合入 main 的 Staging 模型和价格 |
| production | 需要单独审核并合入生产配置，缺失时停止构建 |

每个 profile 独立使用 `deploy/profiles/<profile>/` 下的 line.json、pricing.json 和可选的 plugins/*.js。缺少配置不会回退到其他环境。镜像中包含路由、价格和插件，请确认可见性，只存凭证变量名。请确认工作流有 GHCR 写入权限，CVM 可按 digest 拉取镜像。

## 镜像和部署清单

1. 核对 [Staging 路由](../profiles/staging/line.json) 和 [计费倍率](../profiles/staging/pricing.json)。
2. 选择 staging。只读构建作业运行 go vet、竞态测试、linux/amd64 构建和断网 configure check。发布作业校验归档、架构和标签，将镜像推送至 `ghcr.io/0gfoundation/teetls`，按 digest 签名、验证并生成 SLSA v1 构建来源证明。核对签名注解 source、source_ref、profile、profile_tree，确认源 SHA、main 引用、环境和配置目录版本。生产验收须确认 profile 为 production。
3. 在 Broker 的 `api/teetls` 运行以下 Bash 示例。两个仓库放在同一父目录，provider-deploy 使用基于最新 main 的新分支，并已按 `ops-service/requirements.txt` 安装依赖。`DIGEST` 只填 `sha256:` 和 64 位十六进制摘要，`CANDIDATE` 填新目录名，格式为 `teetls-staging-v<正整数>`。生成器拒绝覆盖已有目录。下例沿用 v10 六渠道，按本次审核后的 v2 启用集合增减参数，只填变量名。

```bash
(
  set -eu
  : "${DIGEST:?请设置镜像摘要}" "${CANDIDATE:?请设置新目录名}"
  [[ "$CANDIDATE" =~ ^teetls-staging-v[1-9][0-9]*$ ]] || exit 1
  python3 deploy/managed/render.py --enable-admin --enable-drain \
    --upstream-key TEETLS_UPSTREAM_ALIYUN_DASHSCOPE_KEY \
    --upstream-key TEETLS_UPSTREAM_BAIDU_QIANFAN_KEY \
    --upstream-key TEETLS_UPSTREAM_BYTEPLUS_ARK_CHAT_KEY \
    --upstream-key TEETLS_UPSTREAM_MINIMAX_CHAT_KEY \
    --upstream-key TEETLS_UPSTREAM_TENCENT_TOKENHUB_KEY \
    --upstream-key TEETLS_UPSTREAM_TENCENT_TOKENHUB_NATIVE_KEY \
    "$DIGEST" "../../../provider-deploy/candidates/$CANDIDATE"
)
```

4. 按 [Owner 映射](#owner-映射)核对或调整变量别名。核对生成的 CVM 名、实例规格、磁盘、OS 和区域。只将 3080 发布为 dstack HTTPS 入口，保留 New API、数据库和 Egress 的内部边界。在 provider-deploy 根目录执行 `python3 tools/check-services.py`，确认目标目录为 `ok`。离线检查不验证线上策略或密钥。然后[提交清单并建机](../../OPERATIONS.md#二新建独立-cvm)。

## 蓝绿发布和排空

正式部署请使用 `--enable-drain` 在 Shell 中挂载独立的 drain-state 卷并注入 `TEETLS_DRAIN_TOKEN`。请 Owner 将它映射到独立的 `service-teetls-drain-token` 并确认 provider-ops 策略生效。镜像构建不需要该 Token。省略开关时不开启排空控制。

### 操作流程

可复制的请求示例见 [ADMIN.md 排空操作](../../ADMIN.md#排空操作)。

使用目标 CVM 独有的 HTTPS 地址，确认 App ID，禁用重定向。令牌通过 Authorization Bearer 传入，控制请求不带查询参数和请求体。不要向共享域名或负载均衡地址发控制命令。

| 方法和路径 | 凭证 | 行为 |
| --- | --- | --- |
| GET /internal/drain-status | READ 或 DRAIN | 查询本实例，不改变状态 |
| PUT /internal/drain | DRAIN | 幂等进入排空，新推理在转发前收到 HTTP 503 和 teetls_draining，在途请求继续 |
| DELETE /internal/drain | DRAIN | 幂等恢复接流，保留原有证明 |

1. 验证新实例的 Quote、模型、真实推理和签名。把 Router、Worker、Gateway 的新流量切到新实例，同时确保旧请求仍能向旧实例取证明和查账。
2. 对旧实例 PUT，确认 `enabled` 和 `draining` 为 true。继续查询状态。若 `rejected_requests` 增加或 `last_rejected_at` 更新，说明仍有调用方请求旧地址，排查后再停机。需要回滚时先 DELETE 并验证旧机恢复，再切流。
3. 等待 `drained=true`。这表示本地处于排空模式，已接收的推理、受保护的读取及待领取的密封证明均已清空。`active_requests` 包含读请求体及等待上游的时间，`active_streams` 是其中正在输出流的子集。`last_inference_at` 是最近一次准入时间，包括随后验证失败的请求。Quote、定价等公开探测不会阻塞排空。
4. `pending_proofs` 仅跟踪密封响应。任何持有 ZG-Res-Key 的调用方均可匿名读取证明，首次成功写出并 flush 后记为已领取。证明仍可在原缓存期内重复读取。未领取而过期的证明计入 `expired_unfetched_proofs`，核对新增异常。该指标不能证明 Gateway 已收到并验签。另行核实 Gateway 无待验签请求、Router 对账完成、旧地址不再被引用，再停机。不要只根据 drained 自动删除 CVM。
5. 排空标记在同一卷上跨 Shell 重启保留。计数、签名缓存和时间戳仅保存在进程内。如果 `started_at` 发生变化，需重新核实上游消费和调用方状态。未配置控制令牌及目录时，READ 仍可观察状态，控制不可用。仅配置一项或复用其他凭证时 Shell 启动失败。

## 启动与故障处理

- bootstrap 禁用网络，首次在空卷上生成 32 字节随机种子，用带独立用途标签的 HMAC-SHA256 派生内部密码和密钥。种子只挂载给 bootstrap。丢失派生文件可从原种子恢复。检测到状态残留但种子缺失或文件内容不一致时拒绝启动，按同一时间点恢复整套卷。
- PostgreSQL 和 New API 的启动命令只从各自卷读取凭证。默认模式的 configure provision 等待 New API，首次创建 root，以短期会话设置分组、价格、插件、渠道和 RetryTimes=0，检查读回值。只向 Shell 的令牌卷写入推理令牌和 log:read 令牌，退出时注销管理会话。额外渠道、路由漂移或缺少费率会阻止新栈就绪。New API 账户仍有独立配额，需监控余额。
- New API 渠道只存占位串。Egress 按已确认的厂商和路径覆盖认证头。Auth.Type 支持 bearer 和 x-api-key。外部资产不注入任何厂商密钥。
- 旧版静态 Vendors 模式仅用于未注入上述策略的独立配置。在审核过的 line.json 内按厂商声明 Auth、Models、Operations 和 Capabilities，使用各自独立的变量。同步更新 Compose 中 egress.environment、cvm.yaml 和 Owner 映射。每个公开模型在 pricing.json 中显式声明 Ratio 与 Completion、固定 Price 或单独的 SpeechRatio。仅使用经审核的同步插件，声明 Plugin 并将审核后的同名 JS 放在 profiles/<profile>/plugins/<key>.js。当前自动配置面向 OpenAI 兼容渠道和同步插件，每实例最多 100 个模型、100 条渠道。
