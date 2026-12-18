# TeeTLS 非链服务

本目录是生成 provider-deploy candidate 的源文件。旧的 compose.line.yaml 仍供已有的手动初始化环境使用。两种模式使用独立卷。不要把已运行的手动环境切到空的 bootstrap 卷。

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

仓库管理员应预先配置 GitHub Environment `teetls-staging`，仅允许 main 部署并设置审批人。工作流引用环境名不会自动启用这些保护。确认 GHCR 包的写入权限和 CVM 按 digest 拉取镜像的权限。镜像中包含路由、价格和插件，调整可见性前检查这些信息是否允许公开。所有配置只能存凭证变量名。

## 镜像和部署清单

1. 核对 [Staging 路由](../profiles/staging/line.json) 和 [计费倍率](../profiles/staging/pricing.json)。初版仅开放 qwen-flash@0gpc 的聊天请求，两个倍率均为 1，仅用于联调。确认 0G PC 不会将流量回送到本线路。
2. 在 main 上手动运行 Publish TeeTLS staging image。source_ref 填 main 或 feat/teetls-supply-line 已推送的分支头完整 SHA，profile 选 staging。该提交须包含对应配置和构建代码。只读构建作业将选定目录中的 line.json、pricing.json 和可选的 plugins/*.js 复制到构建目录，运行 go vet、竞态测试、linux/amd64 构建和断网 configure check。审批前核对源提交和配置目录的 Git tree ID。发布作业校验镜像归档、架构和标签，推送至 ghcr.io/0gfoundation/teetls，按 digest 签名并验证。签名身份对应 main 上的工作流，签名注解 source 和 profile_tree 分别记录业务源码版本和配置版本。
3. 在 api/teetls 运行下列命令生成新目录。使用工作流输出的真实 digest。下例假定两仓库并列放置，生成器拒绝覆盖已有目录。

```sh
python3 deploy/managed/render.py "$DIGEST" ../../../provider-deploy/candidates/teetls-staging-v1
cd ../../../provider-deploy
python3 tools/check-services.py
```

4. 核对候选配置中的节点、磁盘、OS、Secret 名和所有镜像，按 provider-deploy 的非链服务流程提 PR、审核、合入 main。仅在 Owner 确认 workspace、正式映射、可用额度后 apply。只公开 3080 的 dstack HTTPS 入口，TCP 转发器只连 shell:3080。New API、数据库、Egress 不发布端口。独立核验 CVM 度量、签名和厂商 TLS 证据后再接流量。
5. 上游密钥轮换沿用 refresh-secrets，确认 Egress 重建或重启且实际请求使用新值。启动时读取凭证，无进程内热更新。部署版本或路由变更按新 CVM 处理，先排空旧实例上的异步任务。内部数据库和任务状态不会自动迁移。

## 启动与故障处理

- bootstrap 禁用网络，首次在空卷上生成 32 字节随机种子，用带独立用途标签的 HMAC-SHA256 派生内部密码和密钥。种子只挂载给 bootstrap。丢失派生文件可从原种子恢复。检测到状态残留但种子缺失或文件内容不一致时拒绝启动，按同一时间点恢复整套卷。
- PostgreSQL 和 New API 的启动命令只从各自卷读取凭证。configure provision 等待 New API，首次创建 root，以短期会话设置分组、价格、插件、渠道和 RetryTimes=0，检查读回值。只向 Shell 的令牌卷写入推理令牌和 log:read 令牌，退出时注销管理会话。额外渠道、路由漂移或缺少费率会阻止新栈就绪。New API 账户仍有独立配额，需监控余额。
- New API 渠道只存占位串。Egress 按已确认的厂商和路径覆盖认证头。Auth.Type 支持 bearer 和 x-api-key，KeyEnv 使用 TEETLS_UPSTREAM_*_KEY。异步轮询和同源视频内容使用该凭证。外部资产不注入任何厂商密钥。旧配置没有 Auth 时保留既有透传及视频文件模式。
- 多厂商发布时，在审核过的 line.json 内按厂商声明 Auth、Models、Operations 和 Capabilities，使用各自独立的变量。同步更新 Compose 中 egress.environment、cvm.yaml 和 Owner 映射。每个公开模型在 pricing.json 中显式声明 Ratio 与 Completion、固定 Price 或单独的 SpeechRatio。任务插件同时声明 Plugin 并将审核后的同名 JS 放在 profiles/staging/plugins/<key>.js。工作流只开放 staging。当前自动配置面向 OpenAI 兼容渠道和任务插件，每实例最多 100 个模型、100 条渠道。
