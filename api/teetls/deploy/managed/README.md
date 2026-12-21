# TeeTLS 非链服务

本目录是生成 provider-deploy candidate 的源文件。旧的 compose.line.yaml 仍供已有的手动初始化环境使用。两种模式使用独立卷。不要把已运行的手动环境切到空的 bootstrap 卷。

当前版本只开放同步业务和流式响应。不要配置视频、异步图片、任务目录或任务容量。详见[发布范围](../../README.md#当前发布范围)。镜像构建时的 `configure check` 与启动时的 `configure provision` 共用配置校验。

## Owner 映射

在 teetls 服务的策略中分别映射以下变量，按 Staging 环境独立管理。Phala 管理 token 只由 provider-ops 使用。不要将这些值提供给镜像构建、Git、开发机或本地测试。

| 变量名 | 注入目标 | 约束 |
| --- | --- | --- |
| TEETLS_UPSTREAM_0G_PC_KEY | egress | 0G PC 原始 API Key，不含 Bearer 前缀 |
| TEETLS_LINE_TOKEN | shell | 与 Router 共享的推理凭证 |
| TEETLS_READ_TOKEN | shell | 与 Router 共享的账单查询凭证 |
| TEETLS_PROOF_TOKEN | shell | 与 Gateway 共享的证明查询凭证 |

后三项分别使用至少 32 字节的独立随机值。向调用方分发时沿用各自的密钥管理。未完成分发前不要接入 Router/Gateway。

## 发布前准备

在 GitHub Actions 选择 **Publish TeeTLS image**，始终从 main 运行工作流。选择以下一组输入。可选的 `expected_sha` 是预期的完整 40 位提交 SHA，填写后若解析结果不同则停止。

| 用途 | profile | source_ref |
| --- | --- | --- |
| 临时联调 | staging-preview | 本仓库分支名，例如 feat/teetls-supply-line |
| 正式 Staging | staging | main 或 refs/tags/vX.Y.Z |
| 正式生产 | production | main 或 refs/tags/vX.Y.Z |

main 指触发时的提交。临时分支名在解析作业运行时解析为 SHA。正式版本标签必须指向该 main 提交或其祖先。标签使用完整引用，如 `refs/tags/v1.2.3`。注意创建 v 开头的标签可能触发仓库原有 Broker 发布流程，TeeTLS 本身不要求创建标签。

三个 profile 均由手动触发，构建检查通过后直接进入发布作业，无需配置 GitHub Environment 或等待环境审批。请确认两个 GHCR 包各自的写入权限和 CVM 按 digest 拉取镜像的权限。镜像中包含路由、价格和插件，调整可见性前检查这些信息是否允许公开。所有配置只能存凭证变量名。

每个 profile 独立使用 `deploy/profiles/<profile>/` 下的 line.json、pricing.json 和可选的 plugins/*.js。首次仅提供联调配置，正式发布前将审核过的对应目录合入 main。缺少配置会失败，不会回退到联调配置。三个环境均使用不可变 digest 部署。生产验收时应核对签名中的 profile 为 production，不能仅凭镜像仓库或 Tag 判断。这里的 render.py 和 cvm.yaml 仍只生成当前 0G PC 联调部署清单，生产部署需另行审核服务、上游凭证映射和 CVM 资源。

## 镜像和部署清单

1. 核对 [临时联调路由](../profiles/staging-preview/line.json) 和 [计费倍率](../profiles/staging-preview/pricing.json)。初版仅开放 qwen-flash@0gpc 的聊天请求，两个倍率均为 1，仅用于联调。确认 0G PC 不会将流量回送到本线路。
2. 选择 staging-preview 并指定已推送的功能分支。只读构建作业运行 go vet、竞态测试、linux/amd64 构建和断网 configure check。部署前在工作流摘要中核对源提交和配置目录的 Git tree ID。发布作业校验镜像归档、架构和标签，将联调镜像推送至 `ghcr.io/0gfoundation/teetls-preview`，按 digest 签名、验证并生成 SLSA v1 构建来源证明。正式 staging 和 production 共用 `ghcr.io/0gfoundation/teetls`。签名身份对应 main 上的工作流，注解 source、source_ref、profile、profile_tree 分别记录源 SHA、完整 Git 引用、环境和配置目录版本。
3. 在 api/teetls 运行下列命令生成新目录。生成器仅用于 staging-preview，请使用 teetls-preview 包的真实 digest。下例假定两仓库并列放置，生成器拒绝覆盖已有目录。

```sh
python3 deploy/managed/render.py "$DIGEST" ../../../provider-deploy/candidates/teetls-staging-v1
cd ../../../provider-deploy
python3 tools/check-services.py
```

4. 核对候选配置中的节点、磁盘、OS、Secret 名和所有镜像，按 provider-deploy 的非链服务流程提 PR、审核、合入 main。仅在 Owner 确认 workspace、正式映射、可用额度后 apply。只公开 3080 的 dstack HTTPS 入口，TCP 转发器只连 shell:3080。New API、数据库、Egress 不发布端口。独立核验 CVM 度量、签名和厂商 TLS 证据后再接流量。
5. 上游密钥轮换沿用 refresh-secrets，确认 Egress 重建或重启且实际请求使用新值。启动时读取凭证，无进程内热更新。部署版本或路由变更按新 CVM 处理，切流后等待旧实例的同步请求、流式连接、证明读取和对账完成。内部数据库不会自动迁移。旧版如有异步任务，必须在旧实例处理完毕。

## 启动与故障处理

- bootstrap 禁用网络，首次在空卷上生成 32 字节随机种子，用带独立用途标签的 HMAC-SHA256 派生内部密码和密钥。种子只挂载给 bootstrap。丢失派生文件可从原种子恢复。检测到状态残留但种子缺失或文件内容不一致时拒绝启动，按同一时间点恢复整套卷。
- PostgreSQL 和 New API 的启动命令只从各自卷读取凭证。configure provision 等待 New API，首次创建 root，以短期会话设置分组、价格、插件、渠道和 RetryTimes=0，检查读回值。只向 Shell 的令牌卷写入推理令牌和 log:read 令牌，退出时注销管理会话。额外渠道、路由漂移或缺少费率会阻止新栈就绪。New API 账户仍有独立配额，需监控余额。
- New API 渠道只存占位串。Egress 按已确认的厂商和路径覆盖认证头。Auth.Type 支持 bearer 和 x-api-key，KeyEnv 使用 TEETLS_UPSTREAM_*_KEY。外部资产不注入任何厂商密钥。
- 多厂商发布时，在审核过的 line.json 内按厂商声明 Auth、Models、Operations 和 Capabilities，使用各自独立的变量。同步更新 Compose 中 egress.environment、cvm.yaml 和 Owner 映射。每个公开模型在 pricing.json 中显式声明 Ratio 与 Completion、固定 Price 或单独的 SpeechRatio。仅使用经审核的同步插件，声明 Plugin 并将审核后的同名 JS 放在 profiles/<profile>/plugins/<key>.js。当前自动配置面向 OpenAI 兼容渠道和同步插件，每实例最多 100 个模型、100 条渠道。
