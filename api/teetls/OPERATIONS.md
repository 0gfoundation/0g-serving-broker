# TeeTLS 发布与日常运维

本手册适用于通过 `provider-deploy` 部署的 `kind: service`、`service: teetls`。以下流程以 **staging** 受管文本线路为例，支持同步 Chat Completions 和 SSE。生产需要单独审核 profile、Ops 策略、厂商授权、信任登记和流量配置。不要把 staging 的地址、凭据或共享 Key 例外带到生产。

## 先选操作

| 目标 | 走哪条路径 | 何时生效 |
| --- | --- | --- |
| 新环境第一次接入 TeeTLS | [从零接入](#新环境从零接入)，先准备授权与部署源，再接 Router，最后启用 Gateway | 目标线路通过密封推理、验签和对账验收后 |
| 发布代码、修改默认模型、价格、能力或固定配置 | 先查[升级对照表](#升级时哪些配置要改)，再按[发布流程](#发布新版本)切换 | Router 切流、目录同步并通过目标线路验收后 |
| 改变部署时启用的渠道集合 | [持久调整渠道](#持久调整渠道)，新清单、新 CVM。镜像已包含全部目标映射且其余内容不变时可复用原 digest | 新实例切流后 |
| 只轮换已有上游 Key 或服务 Token，变量名和清单不变 | [刷新凭据](#刷新凭据)，原 CVM，可能中断服务 | 刷新完成、调用方配套更新并实测后 |
| 临时加渠道、换 Key、上下架模型或调价 | [运行时操作](#运行时操作)，需要 ADMIN | 只影响目标实例。目录和用户扣费还要等 Router 同步 |
| 撤销有风险的上游 | [紧急停用](#紧急停用)，先隔离、再核查 | 各实例停用和链上授权刷新分别生效 |

## 分工与交接

一人可以兼任多个角色。先按环境确认实际持权人，GitHub 合并权限、Ops 服务授权、合约钱包和运行时令牌分别管理。以下按职责找人，具体 PR 审批人以目标仓库当前规则为准。

| 找谁 | 需要对方做什么 | 交接时确认什么 |
| --- | --- | --- |
| TeeTLS 发布人、Broker 代码审核人 | 审核代码、模型映射、能力和价格，合入 main 后手动发布镜像 | 环境、源码 SHA、构建链接、镜像 digest |
| provider-ops Owner | 授权操作人、核实 Phala workspace、额度、服务策略、Secret 映射和厂商 Key 数字版本，按需发布 Ops | `/whoami` 包含 `teetls`，v2 目录与计划一致，调用方已安排接收凭据 |
| 厂商白名单 Publisher / Guardian | Publisher 新增、恢复或禁用精确的 `identity + origin`，Guardian 可紧急禁用 | 交易已最终确认，目标合约回读正确。日常操作不需要升级治理钱包 |
| provider-deploy 审核人、获授权的服务操作人 | 审核接收密钥的完整清单，合入后按该 PR 的合并 SHA 执行 | 清单 PR、合并 SHA、CVM 名、App ID、独立 HTTPS 地址 |
| PC Trust 维护者 | 审阅 OS、Compose、构建来源、运维可变项和脚本，处理登记规则疑问 | 对应记录已在 Gateway 使用的 Registry 生效 |
| Router、Gateway 值班人 | 协调调用凭据、切流窗口、验证目标线路和回滚 | 新线路可用、旧线路无流量和待处理账单，再由有权限的 CVM 管理人退役 |

发布单只记上述标识、预期变更、操作人、验证结果和回滚目标。密钥走授权的凭据分发渠道。不要贴 Token、厂商 Key、完整厂商目录、请求正文或带证明查询键的 URL。

## 新环境从零接入

首次接入先准备服务和信任登记，再接 Router，最后启用 Gateway。联调期间先隔离用户流量，避免 Router 发布目录后、Gateway 验收前就有用户请求进入新线路。

**适用范围。** 本仓库目前只提供 staging 模型配置。清单生成器、Ops 厂商目录和 Gateway 的 [Phala 部署脚本](https://github.com/0gfoundation/0g-pc-e2ee/blob/2cbb3a094332a028b10ddfe5f541310fedf44be0/deploy/phala/deploy-side.sh) 都有 staging 限制。其他环境需先准备并评审对应的 profile、生成模板、Ops 投递策略、信任注册表和 Gateway 发布支持。单独在 Actions 选 `production` 无法完成这些准备。

| 顺序 | 操作人和任务 | 进入下一步的条件 |
| --- | --- | --- |
| 1 | 按[分工与交接](#分工与交接)确定目标环境、首批渠道、基础模型、别名、能力、价格和稳定线路名。准备 Router Server、Worker、模型注册表和账单存储，以及 Gateway 基础部署、普通链上 Provider 和 PC Trust Registry | 原有线路可用。Gateway 暂不开启 TeeTLS。确认三端版本兼容，Shell 和 Gateway 支持 `zg-sig-v1/teetls-route` 证明 |
| 2 | 合约负责人按[部署手册](contracts/OPERATIONS.md#2-首次部署与自动验收)部署或核实该环境的白名单合约。Publisher [初始化名单](contracts/OPERATIONS.md#批量初始化) | 每个启用渠道的身份与完整 origin 已在 finalized 区块获准。将链 ID、**代理地址**和 HTTPS RPC 写入该环境的 [VendorRegistry 配置](contracts/README.md#接入受管-egress) |
| 3 | Ops Owner 准备独立 workspace、Phala 凭据、服务授权、厂商目录、Key 版本及[服务 Token 映射](deploy/managed/README.md#owner-映射)。发布人准备模型与价格 | [持久调整渠道](#持久调整渠道)中的三处配置一致。Router 能识别基础模型，已安排 LINE 和 READ 的安全分发 |
| 4 | 发布人执行[核对发布源](#一核对发布源)、[构建和建机](#二新建独立-cvm)、[独立验收与信任登记](#三独立验收与信任登记)。首次无旧机，跳过旧机快照 | 拿到已验证的独立 HTTPS 地址，Kind 3 和 Kind 4 均已生效。测试凭据需要轮换时，先[刷新并复验](#刷新凭据)，交付最终凭据 |
| 5 | Router 值班人按下节接入线路，验证公开目录、鉴权预览和屏蔽规则 | 目录里有可密封模型、目标端点及厂商身份，指定屏蔽后预览不再选中该线路 |
| 6 | Gateway 值班人启用 TeeTLS，在备用实例预热并验收，再切流 | 目标线路验证通过，原有线路正常。按[切流验收](#四切流回滚和退役)核对非流式、SSE、厂商、双签名和账单。首次无需排空旧 TeeTLS |

### 首次配置 Router

确认 `FEATURES_SUPPLY_LINES_ENABLED=true` 和 `FEATURES_ROUTING_POLICY_ENABLED=true`。按 [Router 配置结构](https://github.com/0gfoundation/0g-router/blob/main/backend/config.example.yaml) 将下列对象追加到目标环境的 `SUPPLY_LINES_JSON` 数组，Server 和 Worker 使用同一份配置。该数组会整体替换配置文件中的线路，保留已有 Standard 等条目。占位符需在密钥管理系统内替换。

```json
{
  "name": "teetls",
  "tee_enabled": true,
  "group": "teetls",
  "base_url": "https://<app-id>-3080.dstack-<region>.phala.network",
  "token": "<LINE token>",
  "admin_token": "<READ token>"
}
```

- `base_url` 使用实例的 HTTPS 根地址，不带路径、尾斜杠或 `/v1`。`admin_token` 对应 **READ**。ADMIN 和 DRAIN 留给运维。
- 当前 [GCP 部署](https://github.com/0gfoundation/0g-router/blob/main/deploy/gcp/terraform/modules/compute/main.tf) 通过环境变量注入 Secret。更新 Secret 后还要按 Router 发布流程滚动更新两个服务，确认在运行的实例均已加载新值。
- 等 Worker 同步后，在 `GET /v1/providers` 核对 `0x00000001` 前缀的虚拟地址、端点和非空 `provider_identity`。用同一模型调用已鉴权的 `POST /v1/routing/preview`，核对地址、厂商及返回的端点（如有）。加上 `X-0G-Provider-Block: <完整虚拟地址>` 重试预览，确认目标被排除。未通过时先查 Router，暂不启用 Gateway。

### 首次启用 Gateway

1. 按 [Gateway staging 发布手册](https://github.com/0gfoundation/0g-pc-e2ee/blob/2cbb3a094332a028b10ddfe5f541310fedf44be0/deploy/phala/teetls-staging.md) 确认 Gateway 指向同一 Router 和目标 PC Trust Registry。核对 Quote 验证、普通 Provider 链上校验、运行版本检查、预热、`ZG_GATEWAY_PROVIDER_ENFORCE=true` 和 `ZG_GATEWAY_VERIFY_RESPONSES=true`。强制验证会影响普通 Provider，启用前确认它们也能通过。
2. 在 Gateway 的 `deploy/phala/env/staging.env` 中设置 `TEETLS_STAGING=1` 并审核 `TEETLS_SEAL_MODELS`，包括实际使用的别名。部署脚本设置 `ZG_GATEWAY_TEETLS=true`，将这些名称追加到原加密名单。名单也影响 Standard 提供的同名模型。使用支持该开关的发布版本，无需给 Gateway 配置线路 JSON、厂商指纹、Proof Token 或厂商 Key。
3. 检查备用 Gateway 的普通 `/readyz`。开启 TeeTLS 时，普通链上 Provider 和 TeeTLS 线路各需至少一个就绪。仅有 TeeTLS 的环境无法通过该检查。另查预热结果确认目标实例已通过验证，避免另一条健康线路掩盖问题。

首次验收失败时暂停放量，保留原 Gateway 或恢复启用前的配置，恢复 Server 和 Worker 的原线路列表，再验证原有业务。不要停掉尚有请求、证明或账单待处理的实例。

## 升级时哪些配置要改

已启用 TeeTLS、协议兼容、模型加密范围不变时，**换 CVM 通常只需 Router 更新地址并重新加载配置，Gateway 无需重新发布**。先确认新度量已获批，再切换地址。多种变化同时发生时合并执行对应操作。

| 本次变化 | PC Trust | Router Server 和 Worker | Gateway |
| --- | --- | --- | --- |
| 新 CVM，线路名不变 | 按实机摘要核对 Kind 3、Kind 4。新 OS 度量或新 Compose 摘要须在切流前获批，已有有效记录可复用 | 同步更新 `base_url` 并滚动更新，保留 `name`、`tee_enabled` 和 `group`。改名会改变虚拟地址 | 自动从公开目录发现新端点并重新验证 Quote。无需手工填地址或发布，仍需确认新实例预热成功 |
| 只轮换凭据，端点和度量未变 | 复核摘要，无需重复登记 | LINE 变更更新 `token`，READ 变更更新 `admin_token`，两者都需重新加载。只改厂商 Key、ADMIN 或 DRAIN 无需改 Router | 无需改配置。若实例重启换钥，复验密封请求 |
| 新增模型、别名或调整价格 | 运行时调整不改变 Compose。重新构建镜像时按新摘要核对 | 核对模型注册与 Worker 同步，见[生效验证](ADMIN.md#如何验证生效) | 只调价无需更新。需加密的新名称未被现有名单覆盖时，先更新名单并发布 Gateway |
| 签名协议或验证规则变化 | 核对新版本各自的信任要求 | 检查目录和路由协议兼容性 | 先验证版本兼容性，必要时协调发布，不能套用仅换地址的流程 |

## 发布新版本

### 一、核对发布源

1. 记录当前实例、Router 线路和可回滚的配置版本。有管理接口时，用 [GET 配置](ADMIN.md#读取配置) 逐台核对临时变更，特别是停用项、临时换 Key 和未确认价格。把希望重启后保留的变更先同步到部署源。管理接口不返回 Key。
2. 让 Ops Owner 确认授权和密钥版本。用公司账号登录 gcloud，按 [Ops 调用说明](https://github.com/0gfoundation/provider-deploy/blob/main/ops-service/README.md#调用) 查 `/whoami`，再按 [v2 查询示例](https://github.com/0gfoundation/provider-deploy/blob/main/ops-service/README.md#teetls-staging-文本候选目录) 核对启用集合。核对时用已审的渠道名填示例中的 `enabled`。操作人无需取得厂商 Key。
3. 按 [渠道与模型配置](deploy/managed/README.md#文本模型与厂商授权) 核对每个启用渠道、链上授权、模型和报价，未映射本地模型的启用渠道也要检查授权。确认 Router 能解析基础模型，Gateway 能密封目标模型。新域名或新身份先完成[白名单操作](contracts/OPERATIONS.md#查看新增移除恢复)。
4. 如果只更改注入变量集合，且已审核的镜像包含所需配置，复核原构建证明后可直接复用 digest。其他情况将需永久保留的代码和配置合入 Broker main。需要新镜像时，按[构建与生成清单](deploy/managed/README.md#发布前准备)在 [GitHub Actions](https://github.com/0gfoundation/0g-serving-broker/actions/workflows/teetls-publish.yml) 手动运行 Publish TeeTLS image，建议传入预期 main SHA。复制工作流摘要中可运行镜像的 `sha256:…`，勿使用签名、证明或构建归档的 digest。

### 二、新建独立 CVM

1. 按[清单生成示例](deploy/managed/README.md#镜像和部署清单)生成新目录。与上一版逐行比较镜像、网络、挂载、命令、OS、规格及环境变量名和顺序。确认仅入口对外，New API 只能经 Egress 访问厂商。旧实例和清单留作回退。
2. 在 [provider-deploy](https://github.com/0gfoundation/provider-deploy) 提一个只涉及 `candidates/<新目录>/` 的 PR。写明构建链接、digest、变更原因、变量名变化、回滚目标和验收人。通过 `check-services.py` 和清单审核后合入 main。合并不会自动建机。可参考 [v10 清单 PR](https://github.com/0gfoundation/provider-deploy/pull/113)。
3. 获得部署授权后，在 provider-deploy 根目录用自己的 GitHub 和 gcloud 账号执行。将 `MERGE_SHA` 设为**清单 PR 在 main 的合并提交**，不要填 Broker SHA 或分支头。

```bash
git fetch origin main
python3 tools/ops.py apply --commit "${MERGE_SHA:?请设置清单合并提交}"
```

核对目标后输入 `deploy`。记录返回的 App ID 和 VM UUID，核对 Phala 上的目标 Workspace。服务清单保留在 `candidates/`，不走 InferenceServing 注册、ack、watch 或 promote。超时或结果不明时，先请 Owner 按 CVM 名查建机结果，避免重复创建。详见 [Ops 服务流程](https://github.com/0gfoundation/provider-deploy/blob/main/ops-service/README.md#服务部署与刷新密钥)。

### 三、独立验收与信任登记

保持新实例不接用户流量，先做不计费的检查。生产凭据不发到个人工作站。需要独立联调时，由 Owner 提供受控测试环境和限时访问，联调结束后按约定轮换。

- **核对实例。** 以 Phala 的独立地址访问 `GET /v1/quote?legacy=false`，核对 App ID、Quote 签名、DCAP、RTMR3 事件重放、KMS 和密钥绑定。核对实机 Docker Compose 与审核清单。返回 200 只能说明接口可达。
- **核对业务。** 按[接口与凭据](README.md#单一入口与信任边界)核对目录、价格、账单读取和错误令牌拒绝。启用管理模式时检查授权和未确认价。用合成输入先测一个渠道，再逐个覆盖变更渠道、普通响应、SSE 和已声明的工具或 JSON 能力。设小输出上限，按请求 ID 核对目标、签名和用量。实际调用收费，出错先查是否已计费。
- **核对 PC Trust。** 厂商授权限制 Egress 出站，PC Trust 决定 Gateway 能否信任这个 CVM，两者都要核对。按 [Kind 4 官方清单](https://github.com/0gfoundation/0g-pc-trust/blob/main/registry/README.md#teetls-line-provider_teetls_compose) 审核来源、环境变量、脚本、链上合约及其治理。下表两项均需有效。已有有效记录可复用，出现新摘要时在目标环境提交登记 PR。PC Trust 合并会触发发布，确认链上生效及 Gateway 已刷新后再放量。

| 记录 | 如何核对 |
| --- | --- |
| Kind 3 `PROVIDER_OS_IMAGE` | 按顺序拼接 MRTD、RTMR1 和 RTMR2 的原始字节计算 SHA-256。勿使用文本拼接或 Phala 的 OS 文件哈希 |
| Kind 4 `PROVIDER_TEETLS_COMPOSE` | 保存实机 `app_compose` 原始字节，计算 SHA-256，与 Quote 的度量核对。登记名为 `<Router 线路名>-<摘要前八位>`，例如 `teetls-fac978e3`。scope 为空，不填 `provider` |

下例在临时目录提取登记文件。先设置 `SHELL_URL` 为已核对的独立 HTTPS 根地址（无尾斜杠）。示例只核对原始字节和声明的摘要，不验证 Quote 的真伪。仍需独立验签、核对预期部署和公开内容。不要提交整份 Quote。

```bash
(
  set -euo pipefail
  umask 077
  work=$(mktemp -d)
  curl -q -fsS --proto '=https' --max-time 30 \
    "${SHELL_URL:?请设置独立实例地址}/v1/quote?legacy=false" -o "$work/quote.json"
  python3 - "$work" <<'PYTHON'
import hashlib, json, pathlib, sys
work = pathlib.Path(sys.argv[1])
tcb = json.loads((work / "quote.json").read_bytes())["tcb_info"]
if isinstance(tcb, str):
    tcb = json.loads(tcb)
raw = tcb["app_compose"].encode("utf-8")
digest = hashlib.sha256(raw).hexdigest()
if digest != tcb["compose_hash"].lower().removeprefix("0x"):
    raise SystemExit("compose hash mismatch")
record = work / f"teetls-{digest[:8]}.json"
record.write_bytes(raw)
print(record, digest)
PYTHON
)
```

将核对过的文件放入 PC Trust 仓库的 `registry/staging/provider-teetls/`，在 `registry/staging/records.json` 追加记录。按[登记 PR 说明](https://github.com/0gfoundation/0g-pc-trust/blob/main/registry/README.md#the-pull-request-description)写明核验过程、可变配置和替换计划。可参考 [v10 的登记提案](https://github.com/0gfoundation/0g-pc-trust/pull/75)，是否生效以链上记录为准。

**人工审核项。** 即使自动检查通过，也要逐项核对脚本。若 Phala 注入了非空 `init_script`，且登记规则要求为空，保留原始文件，列明脚本用途、版本和摘要，请 PC Trust 维护者在合并前处理。删除字段、格式化 JSON 或追加换行都会改变摘要。也不要直接把实机自报的值当作已批准的度量。

### 四、切流、回滚和退役

1. **先备好回退路径。** 保留旧 CVM、仍安全的旧凭据、旧信任记录和对应 Router 配置。核对新旧端点各自的读账权限。新机不会接管旧机的数据库或证明缓存。开启 [Router 对账](https://github.com/0gfoundation/0g-router/blob/main/backend/pkg/supplyline/consume_log.go) 时，Worker 会延迟查询消费日志。同名线路切换地址后，旧实例的日志不会出现在新实例。切换前记录旧地址、最后核对的窗口和切换时间，安排按旧实例补查，勿仅等下一次 Worker 运行。
2. **协调 Router。** 按[升级对照表](#升级时哪些配置要改)同步更新 Server 和 Worker。按[目录和预览检查](#首次配置-router)确认新端点、厂商身份和路由策略。
3. **核实目标。** 按 [Gateway 验证流程](https://github.com/0gfoundation/0g-pc-e2ee/blob/2cbb3a094332a028b10ddfe5f541310fedf44be0/client/route/TEETLS.md) 确认目标新实例的 Quote 已通过验证。检查新旧实例各自的流量和错误，保留旧端点供在途请求取证明。
4. **再放量。** 用 `X-0G-Encrypted-Transit: required` 发小额非流式和流式请求，确认命中新实例、主签名和路由证明通过、流有正常结束标记。对照 Router 扣费和目标实例消费日志，确认没有回退到其他线路。仅看 `/readyz` 无法确认指定实例。预览与执行跨越切换时可能出现密钥不匹配，监控 409、验签错误及流中断。
5. **失败时回滚。** 暂停放量。若旧机已排空，先恢复并验证旧实例，确认旧授权与凭据仍安全可用，再恢复 Server 和 Worker 的整套旧配置，复验目录、密封请求和对账。保留新机处理已接收的请求和账单。安全事件中不要恢复已撤销的目标或泄露的凭据。
6. **成功后排空。** 按[停机检查](deploy/managed/README.md#蓝绿发布和排空)处理旧机。确认无新流量、在途请求、待验签证明和未结账单，且回滚窗口结束后，再由获授权者核对 App ID 并退役旧 CVM。清单删除和 CVM 删除是两件事。最后清理旧 candidate 和专用凭据，确认没有其他实例依赖旧记录后，按 PC Trust 规则另提退役 PR。不要随新版本一起撤销旧记录。

## 日常操作

### 持久调整渠道

以新增一个文本厂商为例，下面三项分别决定能否出站、能否取得凭据以及重启后能否看到模型。

| 改哪里 | 操作与检查 |
| --- | --- |
| 白名单合约 | 确认准确的 `identity` 和 HTTPS `origin`（含路径）。已获授权的同一对值可复用。多渠道共用时，撤销会影响全部相关渠道 |
| Ops 目录与密钥 | Owner 确认渠道在受支持的集合内。新增目录外厂商还需更新 Ops 目录、校验和绑定规则并发布。设置 `credential_alias`、Secret 映射、启用集合和完整 Key 版本表，核对 [Ops 投递与回滚](https://github.com/0gfoundation/provider-deploy/blob/main/ops-service/README.md#staging-厂商启用投递和回滚)。查询显示 active 不能证明 Key 有效 |
| Broker 与 Router | 按[选择模型](deploy/managed/README.md#选择模型)写入 `line.json` 和 `pricing.json`，确认 Router 注册基础模型。新清单为每个启用渠道声明对应变量名，按上方流程发布 |

永久下架时，先安排替代容量并停用对应模型或渠道，再移除部署源中的映射和不再使用的凭据。先核对共享关系，再决定是否撤销链上授权。Ops 启用集合改变后，旧清单可能无法刷新。仅更改 Ops 不会清除已投递给旧 CVM 的凭据。

### 刷新凭据

适用于同一实例、同一 Compose、同一组且同顺序的环境变量。先确认所有运行时变更均可丢弃或已安排恢复。安排维护窗口或先切走流量，刷新可能重启服务。

1. 厂商 Key 由 Owner 新增 Secret 数字版本并更新 Ops 的完整版本表。仅添加 Secret 版本不会修改固定的厂商版本。服务 Token 由 Owner 更新对应映射的值，提前协调 Router 和运维人员切换。一次刷新会重新投递整套环境，核对本次是否还包含其他变更。
2. 在 provider-deploy 根目录设置 `CANDIDATE`（目录名，不含 `candidates/`）和 `APP_ID`（40 位小写十六进制，无 `app_` 前缀）。核对目标后输入 `refresh`。

```bash
python3 tools/ops.py refresh-secrets "${CANDIDATE:?请设置目标目录名}" --app-id "${APP_ID:?请设置目标 App ID}"
```

3. `applied: asynchronously` 仅表示已受理。等待实例恢复运行，确认应用已经读到新凭据，复查 Quote 和原 Compose 摘要，再逐项实测。换上游 Key 要验证实际渠道认证，换 LINE 或 READ 要从 Router 验证推理或查账，换 ADMIN 或 DRAIN 用只读查询验权。轮换后确认旧凭据失效。Shell Token 每项只接受一个值，提前切走流量或约定维护时间，避免新旧值错配。结果不明时先核实 Phala 状态，不要连续刷新。
4. 失败时由 Owner 检查策略、变量顺序、版本和实例状态。安全可用的旧版本可显式恢复并重新刷新，泄露的凭据应直接撤销重发。若 Compose 摘要改变，暂停接流并重新核对登记。

### 运行时操作

先对目标实例读配置并取最新 ETag，再预检、提交和验证。预检不消费模型，也无法验证 Key 真实有效。按需逐台操作，不会同步到其他实例。完整参数、示例和错误码见 [ADMIN.md](ADMIN.md)。

- [新增渠道](ADMIN.md#新增渠道)后还要[新增模型](ADMIN.md#新增模型)。临时渠道可通过管理接口传入 Key，仍受链上白名单约束。
- [换 Key 或停用渠道](ADMIN.md#换-key-或停用渠道)和[上下架或调价](ADMIN.md#调价下架或恢复模型)按独立变更提交。调价后可能短暂出现 Router 和 New API 价差。以[生效验证](ADMIN.md#如何验证生效)为准。
- 遇到超时、版本冲突或价格未确认，先按[失败处理](ADMIN.md#失败处理)回读状态。重启会丢失整台实例的临时更改，详见[持久化与回退](ADMIN.md#持久化与回退)。

### 紧急停用

通知 Router 值班人隔离受影响流量，并在每个实例停用渠道。涉及恶意上游时，请 Guardian 或 Publisher 禁用对应授权。涉及凭据泄露时，请 Owner 同步撤销和更换 Key。已发出的请求无法追回。按[白名单与可用性](ADMIN.md#白名单与可用性)检查刷新结果和出站拒绝，再更新部署源，防止下次重启意外恢复。
