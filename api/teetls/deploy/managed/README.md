# TeeTLS 非链服务

本目录是生成 provider-deploy candidate 的源文件。旧的 compose.line.yaml 仍供已有的手动初始化环境使用。两种模式使用独立卷。不要把已运行的手动环境切到空的 bootstrap 卷。

当前版本只开放同步业务和流式响应。不要配置视频、异步图片、任务目录或任务容量。详见[发布范围](../../README.md#当前发布范围)。镜像构建时的 `configure check` 校验模型和价格。启动时的 `configure provision` 还要求厂商授权有效。

## Owner 映射

由 provider-ops 生成 TEETLS_UPSTREAMS。其余变量在 teetls 服务的策略中单独映射，按 Staging 环境独立管理。Phala 管理 token 只由 provider-ops 使用。不要将这些值提供给镜像构建、Git、开发机或本地测试。

| 变量名 | 注入目标 | 约束 |
| --- | --- | --- |
| TEETLS_UPSTREAMS | egress | Ops 生成的 schema 2 JSON。列入 cvm.yaml 的 secrets，无需单独映射 Secret |
| TEETLS_UPSTREAM_*_KEY | egress | 每个获批渠道使用独立的原始密钥，变量名与 credential_alias 一致 |
| TEETLS_LINE_TOKEN | shell | 与 Router 共享的推理凭证 |
| TEETLS_READ_TOKEN | shell | 与 Router 共享的账单查询凭证 |
| TEETLS_PROOF_TOKEN | shell | 与 Gateway 共享的证明查询凭证 |
| TEETLS_DRAIN_TOKEN | shell | 可选，仅授权运维人员排空和恢复实例，不分发给 Router 或 Gateway |

四个 Token 分别使用至少 32 字节的独立随机值。向调用方分发时沿用各自的密钥管理。未完成分发前不要接入 Router/Gateway。

## 文本模型与厂商授权

### Ops 投递与启动

1. Ops 在新建或刷新时生成和 `GET /v1/services/teetls/upstreams?schema_version=2` 相同的[完整对象](upstreams.example.json)。CVM 不调用该接口。只向 Egress 注入一次 `TEETLS_UPSTREAMS`，每个渠道的 Key 单独注入。不要混入 v1 的 models、newapi_channel_type 或旧 0G PC Key。
2. Egress 校验 schema_version=2、正整数 version、service=teetls、scope=text-only-chat 和与本地 UpstreamEnvironment 匹配的环境。当前 candidate 必须全禁用。代码预留 status=active 支持获批渠道，开启前须与 Ops 确认该状态值。仅接受 openai-chat、精确 /chat/completions 映射和 HTTPS origin。base_url 与 origin 同主机，origin 含实际版本路径。auth_type 支持 bearer 和 x-api-key。credential_alias 必须为渠道名转大写、连字符换下划线后加 TEETLS_UPSTREAM_ 前缀和 _KEY 后缀。禁用渠道不取 Key、不探测、不建路由。
3. Egress 就绪后，Configure 和 Shell 通过内部 Unix socket 的 GET /catalog 获取模型配置摘要、有效渠道名和期望主机名摘要。仅 Egress 读取地址、认证方式和密钥。Shell 将签名绑定到公开 identity 和实际 TLS 叶证书指纹，并核对已验证连接的主机名摘要。摘要由同一 Egress 提供，Gateway 仍需独立维护证书策略。
4. 渠道、模型或价格变化使用新 CVM 蓝绿部署。仅轮换原有凭证时使用 refresh-secrets，确保 Egress 重启并验证新密钥。旧实例不能靠刷新增加变量。已运行的 v3 继续使用原镜像和清单。

### 选择模型

[联调配置](../profiles/staging-preview/line.json) 为 8 路联调各选一个文本模型，[pricing.json](../profiles/staging-preview/pricing.json) 只提供基础倍率，不含缓存和阶梯价。全部禁用时模型、价格均返回空列表，推理被拒绝。启用时，按以下示例修改 line.json 的对应部分。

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

所有本地模型都要配置价格，包括暂未启用的模型。模型、渠道名和价格会随镜像公开，修改后重新构建发布。仅使用已验证兼容的文本渠道。不要同时声明 Vendors。

聊天模型可在 pricing.json 的 `Capabilities` 中声明 `tools`、`tool_choice` 和 `response_format`。省略时不声明额外能力。`tool_choice` 需同时声明 `tools`。Router 通过 New API 的 `cap:` 标签筛选模型，JSON Mode 与 JSON Schema 共用 `response_format`。按具体渠道的实际支持情况配置，标签不会改变厂商能力或计费倍率。

部署时 configure 会核对已有模型的标签。若与配置不一致，启动检查会失败。修改标签后请使用带独立 New API 数据库的新实例进行蓝绿部署。

### 部署门槛

仅验证注入时使用 `--isolate-egress` 移除 Egress 的公网网络，只连接内部 vendor 网络。不提供上游服务时不能验证推理。生成器默认不申请渠道密钥。获批时逐个指定 `--upstream-key TEETLS_UPSTREAM_EXAMPLE_CHAT_KEY`，只传变量名。首次测试使用假密钥。按 provider-deploy PR #76 的要求，新建独立 candidate，并由 Ops 团队审核完整 manifest 与 Compose 摘要，加入 RECEIVERS 后才能投递。清单或镜像摘要变化都要重新审核。旧 preview 不能复用该清单。

## 发布前准备

在 GitHub Actions 选择 **Publish TeeTLS image**，始终从 main 运行工作流。选择以下一组输入。可选的 `expected_sha` 是预期的完整 40 位提交 SHA，填写后若解析结果不同则停止。

| 用途 | profile | source_ref |
| --- | --- | --- |
| 临时联调 | staging-preview | 本仓库分支名，例如 feat/teetls-supply-line |
| 正式 Staging | staging | main 或 refs/tags/vX.Y.Z |
| 正式生产 | production | main 或 refs/tags/vX.Y.Z |

main 指触发时的提交。临时分支名在解析作业运行时解析为 SHA。正式版本标签必须指向该 main 提交或其祖先。标签使用完整引用，如 `refs/tags/v1.2.3`。注意创建 v 开头的标签可能触发仓库原有 Broker 发布流程，TeeTLS 本身不要求创建标签。

三个 profile 均由手动触发，构建检查通过后直接进入发布作业，无需配置 GitHub Environment 或等待环境审批。请确认两个 GHCR 包各自的写入权限和 CVM 按 digest 拉取镜像的权限。镜像中包含路由、价格和插件，调整可见性前检查这些信息是否允许公开。所有配置只能存凭证变量名。

每个 profile 独立使用 `deploy/profiles/<profile>/` 下的 line.json、pricing.json 和可选的 plugins/*.js。首次仅提供联调配置，正式发布前将审核过的对应目录合入 main。缺少配置会失败，不会回退到联调配置。三个环境均使用不可变 digest 部署。生产验收时应核对签名中的 profile 为 production，不能仅凭镜像仓库或 Tag 判断。这里的 render.py 和 cvm.yaml 仅生成 staging-preview 联调部署清单，生产部署需另行审核服务、上游凭证映射和 CVM 资源。

## 镜像和部署清单

1. 核对 [临时联调路由](../profiles/staging-preview/line.json) 和 [计费倍率](../profiles/staging-preview/pricing.json)。首次仅验收禁用状态下的启动、隔离与刷新。
2. 选择 staging-preview 并指定已推送的功能分支。只读构建作业运行 go vet、竞态测试、linux/amd64 构建和断网 configure check。部署前在工作流摘要中核对源提交和配置目录的 Git tree ID。发布作业校验镜像归档、架构和标签，将联调镜像推送至 `ghcr.io/0gfoundation/teetls-preview`，按 digest 签名、验证并生成 SLSA v1 构建来源证明。正式 staging 和 production 共用 `ghcr.io/0gfoundation/teetls`。签名身份对应 main 上的工作流，注解 source、source_ref、profile、profile_tree 分别记录源 SHA、完整 Git 引用、环境和配置目录版本。
3. 在 api/teetls 运行下列命令生成新目录。生成器仅用于 staging-preview，请使用 teetls-preview 包的真实 digest。下例假定两仓库并列放置，生成器拒绝覆盖已有目录。

```sh
python3 deploy/managed/render.py "$DIGEST" ../../../provider-deploy/candidates/teetls-staging-v4
cd ../../../provider-deploy
python3 tools/check-services.py
```

4. 核对候选配置中的节点、磁盘、OS、Secret 名和所有镜像，按 provider-deploy 的非链服务流程提 PR、审核、合入 main。仅在 Owner 确认 workspace、正式映射、可用额度后 apply。只公开 3080 的 dstack HTTPS 入口，TCP 转发器只连 shell:3080。New API、数据库、Egress 不发布端口。独立核验 CVM 度量、签名和厂商 TLS 证据后再接流量。
5. 上游密钥轮换沿用 refresh-secrets，确认 Egress 重建或重启且实际请求使用新值。启动时读取凭证，无进程内热更新。部署版本或路由变更按新 CVM 处理，切流后等待旧实例的同步请求、流式连接、证明读取和对账完成。内部数据库不会自动迁移。旧版如有异步任务，必须在旧实例处理完毕。

## 蓝绿发布和排空

从 `api/teetls` 生成候选。下面两种模式互斥。省略开关时不开启排空控制。两种模式都只在 Shell 中启用，并单独挂载可写的 drain-state 卷。

### 临时联调

```sh
python3 deploy/managed/render.py --preview-drain "$DIGEST" ../../../provider-deploy/candidates/teetls-staging-v4
```

仅 `staging-preview` 的镜像配置允许 `Line.AllowPreviewDrain=true`。同时要求 Shell 环境变量 `TEETLS_PREVIEW_DRAIN=true`，且不得设置独立的 DRAIN 令牌。生成器不会额外申请 Secret。运维人员需同时获得本环境的 READ 和 PROOF 凭证，使用以下 Python 表达式在内存中计算本节中 DRAIN 对应的 Bearer 值。不要打印、持久化、记录到日志或通过命令行参数传递该值。

```python
import hashlib, hmac, os

key = os.environ["TEETLS_PROOF_TOKEN"].encode()
message = b"teetls-preview-drain-v1\x00" + os.environ["TEETLS_READ_TOKEN"].encode()
bearer = hmac.new(key, message, hashlib.sha256).hexdigest()
```

同一组凭证产生相同控制令牌。临时读取权限到期不会使它失效。结束联调后轮换两份凭证并刷新实例。禁止在正式配置中复制预览许可或开关。

### 独立运维凭证

正式 Staging 和生产需省略 `AllowPreviewDrain` 及 `TEETLS_PREVIEW_DRAIN`，请 Owner 将 `TEETLS_DRAIN_TOKEN` 映射到独立的 `service-teetls-drain-token`，确认 provider-ops 策略已经生效。镜像构建不需要该 Token。预览生成器的 `--enable-drain` 可用于演练这种模式，正式部署应使用正式镜像和审核后的清单。

### 操作流程

使用目标 CVM 独有的 HTTPS 地址，确认 App ID，禁用重定向。令牌通过 Authorization Bearer 传入，控制请求不带查询参数和请求体。不要向共享域名或负载均衡地址发控制命令。

| 方法和路径 | 凭证 | 行为 |
| --- | --- | --- |
| GET /internal/drain-status | READ 或 DRAIN | 查询本实例，不改变状态 |
| PUT /internal/drain | DRAIN | 幂等进入排空，新推理在转发前收到 HTTP 503 和 teetls_draining，在途请求继续 |
| DELETE /internal/drain | DRAIN | 幂等恢复接流，保留原有证明 |

1. 验证新实例的 Quote、模型、真实推理和签名。把 Router、Worker、Gateway 的新流量切到新实例，同时确保旧请求仍能向旧实例取证明和查账。
2. 对旧实例 PUT，确认 `enabled` 和 `draining` 为 true。继续查询状态。若 `rejected_requests` 增加或 `last_rejected_at` 更新，说明仍有调用方请求旧地址，排查后再停机。需要回滚时先 DELETE 并验证旧机恢复，再切流。
3. 等待 `drained=true`。这表示本地处于排空模式，已接收的推理、受保护的读取及待领取的密封证明均已清空。`active_requests` 包含读请求体及等待上游的时间，`active_streams` 是其中正在输出流的子集。`last_inference_at` 是最近一次准入时间，包括随后验证失败的请求。Quote、定价等公开探测不会阻塞排空。
4. `pending_proofs` 仅跟踪密封响应。配置了 PROOF 凭证时，仅该凭证成功写出签名响应并 flush 后才记为已领取。证明仍可在原缓存期内重复读取。未领取而过期的证明计入 `expired_unfetched_proofs`，核对新增异常。该指标不能证明 Gateway 已收到并验签。另行核实 Gateway 无待验签请求、Router 对账完成、旧地址不再被引用，再停机。不要只根据 drained 自动删除 CVM。
5. 排空标记在同一卷上跨 Shell 重启保留。计数、签名缓存和时间戳仅保存在进程内。如果 `started_at` 发生变化，需重新核实上游消费和调用方状态。未开启预览且未配置控制令牌及目录时，READ 仍可观察状态，控制不可用。仅配置一项或复用其他凭证时 Shell 启动失败。

## 启动与故障处理

- bootstrap 禁用网络，首次在空卷上生成 32 字节随机种子，用带独立用途标签的 HMAC-SHA256 派生内部密码和密钥。种子只挂载给 bootstrap。丢失派生文件可从原种子恢复。检测到状态残留但种子缺失或文件内容不一致时拒绝启动，按同一时间点恢复整套卷。
- PostgreSQL 和 New API 的启动命令只从各自卷读取凭证。configure provision 等待 New API，首次创建 root，以短期会话设置分组、价格、插件、渠道和 RetryTimes=0，检查读回值。只向 Shell 的令牌卷写入推理令牌和 log:read 令牌，退出时注销管理会话。额外渠道、路由漂移或缺少费率会阻止新栈就绪。New API 账户仍有独立配额，需监控余额。
- New API 渠道只存占位串。Egress 按已确认的厂商和路径覆盖认证头。Auth.Type 支持 bearer 和 x-api-key。外部资产不注入任何厂商密钥。
- 旧版静态 Vendors 模式仅用于未注入上述策略的独立配置。在审核过的 line.json 内按厂商声明 Auth、Models、Operations 和 Capabilities，使用各自独立的变量。同步更新 Compose 中 egress.environment、cvm.yaml 和 Owner 映射。每个公开模型在 pricing.json 中显式声明 Ratio 与 Completion、固定 Price 或单独的 SpeechRatio。仅使用经审核的同步插件，声明 Plugin 并将审核后的同名 JS 放在 profiles/<profile>/plugins/<key>.js。当前自动配置面向 OpenAI 兼容渠道和同步插件，每实例最多 100 个模型、100 条渠道。
