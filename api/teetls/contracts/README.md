# TeeTLS 厂商白名单

首次部署、自动验收、批量初始化、添加或移除授权及权限交接见 [操作手册](OPERATIONS.md)。配套文件包括 [环境变量示例](script/registry.env.example)、[厂商清单示例](script/vendors.example.json) 和 [管理脚本](script/registry.py)。

每个环境部署独立的 TeeTLSVendorRegistry。合约公开保存 identity、origin 和 enabled。授权键为 `keccak256(abi.encode(identity, origin))`。同一身份可添加多个地址，每个地址独立启停。相同身份和地址的所有渠道共享一条授权。渠道名、模型、价格、认证信息和密钥不参与授权。链上历史永久公开，禁止在地址中包含任何凭证。

## Staging 合约地址

2026-12-28 部署于 **0G Galileo 测试网（Chain ID `16602`）**，使用 [Broker 提交 `a53fcaf2`](https://github.com/0gfoundation/0g-serving-broker/commit/a53fcaf22a48fd72ddbb6061de09fe7ff007d8d5)。以下地址已在最终确认区块 `73354604` 核验，仅供 staging 使用。

| 合约 | 地址（点击查看区块浏览器） | 运维配置与用途 |
| --- | --- | --- |
| **TransparentUpgradeableProxy** | [`0x0355B784DaB5FC8bfC6a3FF4372276582419b414`](https://chainscan-galileo.0g.ai/address/0x0355B784DaB5FC8bfC6a3FF4372276582419b414) | `REGISTRY`，白名单读写入口，也是 [staging/line.json](../deploy/profiles/staging/line.json) 中的 `VendorRegistry.Address` |
| TeeTLSVendorRegistry | [`0x44b85eBb5469CB14c45DEd6a23C184073f2C6dba`](https://chainscan-galileo.0g.ai/address/0x44b85eBb5469CB14c45DEd6a23C184073f2C6dba) | `CURRENT_IMPLEMENTATION`，首次部署的实现合约 |
| TimelockController | [`0x967B0Bfab74dA544393C614016146b742EeeB472`](https://chainscan-galileo.0g.ai/address/0x967B0Bfab74dA544393C614016146b742EeeB472) | `TIMELOCK`，持有 ProxyAdmin 所有权，初始延迟 48 小时 |
| ProxyAdmin | [`0x27046Ef6dcB07773dAcfe3417D4a26b74121Be87`](https://chainscan-galileo.0g.ai/address/0x27046Ef6dcB07773dAcfe3417D4a26b74121Be87) | 由代理创建，运维脚本自动读取，无需单独配置 |

升级后代理地址保持不变。请用 `cast implementation "$REGISTRY" --rpc-url "$RPC_URL"` 核对当前实现，更新运维配置中的 `CURRENT_IMPLEMENTATION`，并在此处追加升级记录。

## 代理与治理

[部署脚本](script/Deploy.s.sol) 使用锁定版本的 OpenZeppelin Contracts 5.6.1。**TeeTLS 和所有业务操作始终使用 TransparentUpgradeableProxy 的地址**。白名单、索引、现任和待接任的角色都保存在代理中。构造代理时一次性调用 `initialize(publisher, guardian)`，实现合约禁止初始化。OpenZeppelin 代理自行创建 ProxyAdmin，只有时间锁可以通过它更换实现。

| 环境变量 | 职责 |
| --- | --- |
| `PUBLISHER` | 新增、启用、禁用厂商，提名 Publisher 和 Guardian。建议使用 2/3 多签 |
| `GUARDIAN` | 可立即提交禁用交易，不能新增或重新启用。使用独立安全运维钱包 |
| `UPGRADE_GOVERNOR` | 独立的升级治理地址。建议生产使用另一套 2/3 或 3/5 多签。可以提案、取消和到期执行，不能直接调用 ProxyAdmin 升级 |

首次部署要求这三个地址非零且互不相同。脚本不验证钱包类型、签名阈值或签名人是否独立，后续提名也需人工核对。时间锁初始延迟 **48 小时**，只有它自己有默认管理员权限，变更延迟和授予治理角色也需走时间锁。部署者没有额外权限。多签失去法定人数可能使后续升级无法执行。升级权限可以改变全部白名单逻辑，TEE 度量不会反映代理背后的实现变动。监控时间锁提案、取消、执行、治理角色变更及代理的 Upgraded 事件。

**旧版直接部署的合约不能原址升级。** 若已有旧实例，另建代理，冻结旧名单变更并核对最终确认区块的记录和角色。按原顺序重建白名单，将原禁用项重新禁用，必要时重新提名待接任角色。核对状态后再把新地址写入受管配置并发布。迁移期间不要让服务接入尚未核对的代理。后续兼容升级沿用同一代理。

## 本地验证

在 `api/teetls/contracts` 下使用 Foundry（forge、cast、anvil）、Solidity 0.8.30、npm、Python 3.9+、jq 和 Broker 使用的 Go 工具链。

```sh
npm ci --ignore-scripts
./script/test-local.sh
```

脚本演练部署验收、厂商批量初始化和启停、三种角色交接与旧权限撤销。它还运行 Solidity 单测、模糊测试和升级校验器测试，在回环地址启动独立 Anvil，用实际部署脚本初始化代理。它验证拒绝越权、取消提案和到期前执行失败，推进本地链时间后升级到带追加存储字段的测试 V2。升级前后对比角色、厂商、批量授权和管理权，执行两遍已有 TeeTLS Go 读链与 Egress 测试，最后验证待接任角色仍可接受提名。只使用 Anvil 本地账户和模拟上游。测试 V2 仅在 `test/` 中，禁止用于正式部署。

## 首次部署

第一次使用 Foundry 时，请先阅读 [创建或导入加密钱包](OPERATIONS.md#准备-foundry-加密钱包) 和 [私钥保管与交接](OPERATIONS.md#私钥保管与交接)，核对账户地址并验证备份。

导出 `RPC_URL`、`EXPECTED_CHAIN_ID`、`DEPLOYER_ACCOUNT`、`DEPLOYER`（部署地址）和上表三个变量。使用可信 RPC 和 Foundry 加密账户。先在相同提交完成本地验证，保留编译产物。

```sh
forge build
# 先模拟，确认链、角色和费用后，才在同一命令末尾追加 --broadcast
forge script script/Deploy.s.sol:Deploy --rpc-url "$RPC_URL" --sender "$DEPLOYER" --account "$DEPLOYER_ACCOUNT"
```

核对广播回执和返回值。将 `registry`、`implementation` 和 `timelock` 分别导出为 `REGISTRY`、`CURRENT_IMPLEMENTATION`、`TIMELOCK`。部署有多笔交易，不能把第一笔合约创建地址当成代理。记录链、地址、构建提交、编译器版本、锁文件、实现字节码及完整的 `out/TeeTLSVendorRegistry.sol/TeeTLSVendorRegistry.json`。把这份实现产物归档到构建目录外，供下次升级使用。

```sh
cast implementation "$REGISTRY" --rpc-url "$RPC_URL"  # CURRENT_IMPLEMENTATION
ADMIN=$(cast admin "$REGISTRY" --rpc-url "$RPC_URL")
cast call "$ADMIN" 'owner()(address)' --rpc-url "$RPC_URL"  # TIMELOCK
cast call "$TIMELOCK" 'getMinDelay()(uint256)' --rpc-url "$RPC_URL"  # 172800
for role in PROPOSER_ROLE CANCELLER_ROLE EXECUTOR_ROLE; do
    cast call "$TIMELOCK" 'hasRole(bytes32,address)(bool)' "$(cast keccak "$role")" "$UPGRADE_GOVERNOR" --rpc-url "$RPC_URL"
done
for role in publisher guardian pendingPublisher pendingGuardian; do
    cast call "$REGISTRY" "$role()(address)" --rpc-url "$RPC_URL"
done
cast call "$REGISTRY" 'getAllVendors()((string,string,bool)[])' --rpc-url "$RPC_URL"
cast call "$REGISTRY" 'getEnabledVendors()((string,string,bool)[])' --rpc-url "$RPC_URL"
```

## 日常管理

新部署的合约列表为空。Publisher 逐条执行 addVendor，新增即启用。identity 取 Ops 的公开身份，最长 50 字节，与 TeeTLS 和 Router 的限制一致。origin 取确切 HTTPS 地址及基础路径（例如 https://a.example/v1），大小写和路径逐字匹配。不要使用 base_url、渠道名或完整推理 URL 代替它们。

```sh
# 单签示例。多签通过钱包提交相同的方法和参数。
cast send "$REGISTRY" 'addVendor(string,string)' "$IDENTITY" "$ORIGIN" --rpc-url "$RPC_URL" --account "$PUBLISHER_ACCOUNT"
cast call "$REGISTRY" 'isAllowed(string,string)(bool)' "$IDENTITY" "$ORIGIN" --block finalized --rpc-url "$RPC_URL"
```

Publisher 或 Guardian 可执行 disableVendor(string,string)，只有 Publisher 可以执行 enableVendor(string,string)。修改地址时先添加新地址并等待最终确认，再切换配置，最后禁用旧地址。禁用保留历史条目。转移角色时由 Publisher 调用 proposePublisher 或 proposeGuardian，候选地址执行对应的 acceptPublisher 或 acceptGuardian。传入零地址可取消提名。

## 升级现有代理

[升级脚本](script/upgrade.py) 为多签生成并模拟时间锁交易，不读取私钥或直接广播。仅支持保留原 ABI、原有普通存储不变、按需追加字段且**无需迁移调用**的升级。不得修改 `Vendor[]` 元素结构、原有字段顺序、索引算法、初始化命名空间或加入 UUPS 升级入口。校验器比较编译器存储布局和原有 ABI，并检查新旧实现链上运行时代码。它无法证明业务语义、手写存储槽或命名空间安全，仍需独立审查可信构建和源码。

1. 仅部署新版实现，沿用原代理、ProxyAdmin 和时间锁。用已审核的新提交执行本地验证，核对当前网络和旧实现地址。将旧版归档产物路径赋给 `OLD_ARTIFACT`。不要重新运行首次部署脚本。
2. 用下列命令模拟创建，确认后追加 `--broadcast`。将新地址导出为 `NEW_IMPLEMENTATION`。保留原 `CURRENT_IMPLEMENTATION` 和其他部署变量。

```sh
forge create src/TeeTLSVendorRegistry.sol:TeeTLSVendorRegistry \
    --rpc-url "$RPC_URL" --account "$DEPLOYER_ACCOUNT"
```

3. 在可信工作目录生成提案。核对链、代理、ProxyAdmin、时间锁、两个实现、操作 ID 和延迟。由升级多签以普通 CALL 提交 JSON 的 `to`、`value`、`data`。交易目标必须是时间锁，金额为零。仅生成文件不会启动倒计时。

```sh
NEW_ARTIFACT=out/TeeTLSVendorRegistry.sol/TeeTLSVendorRegistry.json
python3 script/upgrade.py schedule "$OLD_ARTIFACT" "$NEW_ARTIFACT" > schedule.json
OP=$(jq -er .operation schedule.json)
# 提案上链后查询执行时间。若发现异常，多签向 TIMELOCK 提交下面的 cancel 数据
cast call "$TIMELOCK" 'getTimestamp(bytes32)(uint256)' "$OP" --rpc-url "$RPC_URL"
cast calldata 'cancel(bytes32)' "$OP"
```

4. 等待时间锁到期后在同一环境重新生成执行交易。检查脚本退出码、操作 ID 和完整交易，再由同一多签提交。**同一代理一次只处理一个升级**。脚本的当前实现检查发生在生成交易时，时间锁执行时不会自动检查旧版本。若其他操作已更换实现或治理配置，应取消旧提案并重新评估。切勿复用过期的执行数据。

```sh
python3 script/upgrade.py execute "$OLD_ARTIFACT" "$NEW_ARTIFACT" > execute.json &&
    jq -e --arg op "$OP" '.operation == $op' execute.json
# 执行上链后
cast call "$TIMELOCK" 'isOperationDone(bytes32)(bool)' "$OP" --rpc-url "$RPC_URL"
cast implementation "$REGISTRY" --rpc-url "$RPC_URL"
```

5. 等待最终确认。重复首次部署的查询，对比升级前后的管理员、时间锁、当前及待接任角色、厂商列表、禁用项及批量授权，核对升级期间的正常业务变更。确认 TeeTLS 下次刷新成功。归档新产物及交易回执，更新 `CURRENT_IMPLEMENTATION`。已执行的升级不能直接取消，纠错也应通过经验证的兼容升级，不要盲目回退到旧布局。

## 接入受管 Egress

在镜像内的 line.json 顶层增加 VendorRegistry。以下为格式示意，请换成已部署的地址和该环境的可信 RPC，禁止使用环境变量覆盖。RPC 需要支持 finalized 和按区块号读取合约。

```json
{
  "VendorRegistry": {
    "ChainID": 16602,
    "Address": "<deployed-registry-address>",
    "RPCs": ["https://evmrpc-testnet.0g.ai"],
    "RefreshSeconds": 60,
    "MaxAgeSeconds": 300
  }
}
```

- 启用 ChatModels 的实例必须配置该项。发布时 configure check 离线校验链 ID、合约地址、RPC 和刷新间隔。默认模式下 Egress 在监听前校验全部启用渠道，包括没有本地模型的渠道。启用运行时管理后，Shell 在启动时发起全量检查，随后定期刷新。Egress 只允许通过私有 socket 使用固定的合约和 RPC 查询授权。通过校验并建立凭证会话前不转发推理。缺少配置、读取失败或任一启用项没有授权都会阻止服务就绪。旧式静态 Vendors 配置不能同时接收 TEETLS_UPSTREAMS。
- 刷新间隔可设为 1 到 240 秒，省略或 0 时默认 60 秒。每次在同一 finalized 区块批量检查，最多配置 4 个 HTTPS RPC，按顺序尝试，每个超时 5 秒。明确的拒绝不会触发换节点重试。信任所配置的 RPC，不在 CVM 内验证区块共识。
- 渠道来源默认为环境变量。启用管理接口后也允许临时新增。只有启用、有已上架模型且通过授权的路由才能使用。新增渠道（含禁用项）、换 Key、重新启用和扩展生效模型路由均需授权。已经撤销的其他渠道保持暂停，允许逐个下架。正常撤销生效需等待交易最终确认和下次刷新。管理模式下，Shell 拒绝未授权渠道的新请求，Egress 拦截尚未通过出站检查的请求，不中断已发送的请求。按 RPC 顺序读取节点可见的最新 finalized 区块，不接受低于已观察高度的快照。遇到落后节点会尝试备用节点。Egress 在进程内记录最高已验证高度，包括厂商预检被拒、dry run 和刷新回包丢失的情形。Shell 单独重启时仍受这个高度约束。重置会话和更新渠道凭证时，Egress 会核对准入检查的区块高度。若期间已读到更高区块，Egress 拒绝写入，保留当前状态。旧会话迟到的刷新仍可撤销相同渠道、身份和地址的授权，不能恢复授权。
- `MaxAgeSeconds` 省略或为 0 时取 300 秒，上限也是 300 秒。下限为刷新间隔加上每个 RPC 的 5 秒预算，再加 30 秒区块延迟余量。构建和启动时拒绝不符合要求的组合。建议使用默认值并配置两个独立的可信 RPC。
- 读取时只接受距当前时间不超过 120 秒的 finalized 区块，且区块的剩余有效期必须足够完成下一轮刷新及全部 RPC 重试。时间超前超过 30 秒也会拒绝。过旧、落后或不可用的节点会触发备用 RPC，即使冷启动也会检查区块时间。Egress 重启会丢失内存中的高度下限，时间窗口内仍需信任 RPC 的最终性和 CVM 时钟。
- 每个渠道的截止时间取区块时间和成功读取时间中较早者，再加 `MaxAgeSeconds`。例如 12:00:00 的区块在 12:00:20 被读到，按默认配置最迟 12:05:00 失效。重复读取同一旧区块、单独更新其他渠道、刷新失败都不能延长该渠道的授权。
- RPC 全部故障时，两种模式仅在上述期限内沿用上一次有效授权。到期即拒绝该渠道新推理（503），不依赖后台定时器执行。Egress 在发往厂商前再次检查，不打断已发出的请求。下一次成功刷新后按新授权自动恢复。明确拒绝立即生效，不等待到期。撤销或过期不会自动从模型目录删除记录。
- 新增厂商、换 Key 和重新启用厂商仍须实时查链，失败返回 503。管理模式下可通过 `GET /internal/config` 查看各渠道的验证高度和截止时间。监控 `TeeTLS registry verified` 和 `TeeTLS registry refresh failed` 日志，建议连续两次失败时告警，并在超过最近成功记录的 `expires_at` 仍未刷新时升级告警。
- 管理模式可在 line.json 顶层设置 `ControlTimeoutSeconds`，控制 Shell 的内部管理调用和 Egress 控制接口写超时。省略或设为 0 时使用 150 秒，显式范围为 25 到 3600 秒，覆盖最多 4 个 RPC 共 20 秒的查询预算。已鉴权的管理接口 HTTP 写超时为两次内部调用预算加 60 秒，默认 360 秒。推理超时 `TimeoutSeconds` 独立配置。
- 重新部署前，先在链上核对所有启用项。白名单合约本身不会修改任何 CVM 配置或授予 PC Trust Compose 审批。
