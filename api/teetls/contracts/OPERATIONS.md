# TeeTLS 厂商白名单操作手册

适用于首次部署、交接和日常管理。合约升级按 [升级步骤](README.md#升级现有代理) 操作。生产和测试环境分别部署、分别保管配置与回执。所有命令在 Broker 仓库的 `api/teetls/contracts` 下用 Bash 执行。

## 1. 分工与准备

| 角色 | 提供什么 | 能做什么 |
|---|---|---|
| Deployer | 部署钱包地址和 Gas | 创建时间锁、实现和代理，无默认管理权限 |
| Publisher | 业务管理钱包或多签地址 | 添加、禁用、启用厂商，提名 Publisher 和 Guardian |
| Guardian | 独立运维钱包地址 | 紧急禁用厂商 |
| Upgrade Governor | 独立治理多签地址 | 提案、取消和到期执行升级或治理角色变更 |

**推荐在部署时直接把三个管理角色指定给最终持有人。** 你代部署只需要他们的公开地址。若由同事独立部署，交付已审核的 Git 提交、网络、四个地址和经确认的厂商清单。各自保管自己的签名设备。不要传递私钥、助记词、厂商 Key 或 TeeTLS Token。

请逐个确认钱包在目标链可用，多签成员和阈值正确。部署脚本要求三个管理地址非零且互异，本手册另要求部署钱包与它们分离。自动检查无法判定钱包是否真的由预期的人控制。

准备 Foundry（本地验证版本 1.7.1）、Solidity 0.8.30、Python 3.9+、jq、OpenSSL、npm 和项目所需 Go。以下示例用加密 Foundry 账户。多签只需在钱包中提交生成的交易。RPC 需要支持 `finalized` 和指定区块的读取。避免在开启命令跟踪的终端使用带凭证的 RPC。

### 准备 Foundry 加密钱包

仅在本机用 Foundry 签名的部署者或单签操作员需要此步骤。只查询、验收或生成未签名交易时无需钱包。使用多签或硬件钱包时，由持有人在各自设备上签名，切勿把签名人的私钥或助记词导入部署机。

在可信终端执行以下准备命令。示例使用 staging 部署账户名，每个环境和角色使用独立的钱包。若账户已存在，直接核对地址或选择新名称，不要覆盖旧文件。

```bash
set +x
umask 077
ACCOUNT=teetls-staging-deployer
KEYSTORE_DIR="$HOME/.foundry/keystores"
mkdir -p "$KEYSTORE_DIR"
```

**新建和导入二选一。** Foundry 会交互式提示设置加密密码。请使用独立强密码。

- **新建专用部署钱包（推荐）**。务必同时提供目录和账户名。直接运行不带路径的 `cast wallet new` 会把明文私钥打印到终端。Foundry 1.7.1 新建时的 `Enter secret` 提示要求设置钱包加密密码，私钥由工具生成。

```bash
cast wallet new "$KEYSTORE_DIR" "$ACCOUNT"
```

- **导入已有单签钱包**。在 `Enter private key` 的隐藏提示中输入本人保管的私钥，再在 `Enter password` 提示中设置本地加密密码。不要将私钥拼进命令。导入不会撤销其他设备或备份中原有的私钥副本。

```bash
cast wallet import "$ACCOUNT" --interactive
```

确认文件存在，限制读取权限，再用密码解锁并核对公开地址。

```bash
chmod 600 "$KEYSTORE_DIR/$ACCOUNT"
cast wallet address --account "$ACCOUNT"
```

部署时在下节的 `registry.env` 中将 `DEPLOYER_ACCOUNT` 填为账户名（如 `teetls-staging-deployer`），将 `DEPLOYER` 填为上一步输出的完整地址。导入钱包时应与事先确认的地址一致。单签运维时将第 3 节的 `SIGNER_ACCOUNT` 指向相应角色的本地账户名。签名时由 Forge 或 Cast 在本机解锁，**配置文件只填账户名和公开地址，不填私钥或解锁密码**。

### 私钥保管与交接

- 不要把私钥、助记词或密码放入命令行参数、环境变量、脚本、Git、聊天或日志。不要在录屏、共享终端或开启调试跟踪的会话中导入。加密文件只能保护静态存储，不能防止已被入侵的主机在解锁时窃取密钥。
- 按团队规范将加密钱包文件和密码分开保管，使用隔离环境验证备份能恢复到同一公开地址，再充值或授予权限。没有其他有效备份时，丢失文件或忘记密码可能导致永久失去控制权。
- 部署钱包只保留必要的 Gas。不要在公共网络使用 Anvil 测试私钥。生产环境优先使用硬件钱包和多签，参考 [Foundry 密钥管理建议](https://www.getfoundry.sh/best-practices#key-management)。
- 交接时按第 5 节转移链上角色，不交付钱包文件或密码。怀疑泄露时立即暂停使用并通知安全负责人，从可信设备迁移资金、替换受影响的角色并检查待执行提案。更改本地密码无法使已泄露的私钥失效。

### 准备部署配置

管理已部署的 staging 实例时，请按 [Staging 合约地址](README.md#staging-合约地址) 填写 `REGISTRY`、`CURRENT_IMPLEMENTATION` 和 `TIMELOCK`，核对链 ID 为 `16602`。跳过第 2 节的部署步骤，直接按第 3、4 节初始化或维护白名单。

```bash
set +x
umask 077
WORK="$HOME/teetls-registry/staging"   # 每个网络及部署单独建目录
mkdir -p "$WORK"
# 仅首次创建，已有配置不要覆盖
cp -n script/registry.env.example "$WORK/registry.env"
# 在本机填好网络和钱包地址，首次部署前保留最后三个合约地址为空
source "$WORK/registry.env"
ops() { python3 script/registry.py "$@"; }
```

在新终端重新设置 WORK、加载配置和定义 ops。日常查询只需有 Python 和 cast，验收还需部署时归档的实现产物。环境变量见 [示例](script/registry.env.example)。不要把真实配置和临时 JSON 放入 Git。

## 2. 首次部署与自动验收

先核对 Git 提交，确保无未审查修改。每一步成功后再进行下一步。

```bash
git rev-parse HEAD
npm ci --ignore-scripts
./script/test-local.sh
forge build
cast chain-id --rpc-url "$RPC_URL"
cast wallet address --account "$DEPLOYER_ACCOUNT"
cast balance "$DEPLOYER" --rpc-url "$RPC_URL"
deploy=(forge script script/Deploy.s.sol:Deploy --rpc-url "$RPC_URL" --sender "$DEPLOYER" --account "$DEPLOYER_ACCOUNT")
"${deploy[@]}"
```

确认链 ID、部署钱包、管理地址和预计费用。模拟通过后只广播一次。

```bash
"${deploy[@]}" --broadcast
RUN="broadcast/Deploy.s.sol/$EXPECTED_CHAIN_ID/run-latest.json"
jq '.transactions[] | {contractName,contractAddress,hash}' "$RUN"
```

若设置了 FOUNDRY_BROADCAST，请使用实际输出路径。遇到中途中断，先核对已确认交易、nonce 和部署回执。不要直接重发整套部署。

| 从本次成功回执读取 | 写入 `$WORK/registry.env` | 用途 |
|---|---|---|
| TransparentUpgradeableProxy | REGISTRY | 业务合约唯一入口，配置给 TeeTLS |
| TeeTLSVendorRegistry | CURRENT_IMPLEMENTATION | 核对代码及后续升级 |
| TimelockController | TIMELOCK | 管理升级和治理角色 |

```bash
source "$WORK/registry.env"
ARTIFACT=out/TeeTLSVendorRegistry.sol/TeeTLSVendorRegistry.json
cp "$ARTIFACT" "$WORK/$CURRENT_IMPLEMENTATION.json"
git rev-parse HEAD >"$WORK/commit.txt"
ops verify --initial
# 等部署交易进入 finalized 后再次执行，再开始写名单
ops verify --initial --finalized --artifact "$WORK/$CURRENT_IMPLEMENTATION.json" >"$WORK/initial.json"
jq -e '.verified' "$WORK/initial.json"
```

验收会在同一高度检查链 ID、代理指向、实现运行时代码、ProxyAdmin 的所有者、时间锁延迟、三种治理权限、现任及待接任角色。初始验收还要求名单为空、延迟恰好为 48 小时。日常复核去掉 `--initial`，允许已有厂商和更长的时间锁。待接任角色未清空时验收会失败。

`verified: true` 表示脚本检查的地址符合预期。检查范围包括部署者、配置的角色、零地址和显式传入的旧地址，无法枚举所有历史授权。另请核对创建回执、合约源码和 RoleGranted / RoleRevoked 事件。将网络、地址、交易哈希、Git 提交、编译器与依赖版本、实现产物、验收结果交给接管人。部署账户不需要参与后面的管理交易。

## 3. 如何提交一笔交易

[registry.py](script/registry.py) 仅读取链上状态和模拟调用。写操作会输出未签名的交易 JSON，**不会更改链上状态**。默认在 latest 对应的区块进行检查。命令失败返回非零退出码，停止提交，重新读取状态。模拟不保证之后执行时状态不变。

- 多签检查 `chainId`、`sender`、`to`、`method`、`args`、`value` 和 `data`，由 sender 对应的钱包发起普通 CALL，金额为零。白名单及提名交易的目标是代理，治理角色交易的目标是时间锁。JSON 是供审核的交易参数，不能直接当作钱包批量导入文件。
- 单签可使用以下示例。先按下一节生成 `$WORK/tx.json`，确认内容，并将 SIGNER_ACCOUNT 设置为对应的 Foundry 账户名。批量操作要先逐条取出交易。确认签名钱包地址等于 sender，再广播。

```bash
TX="$WORK/tx.json"
jq . "$TX"
cast wallet address --account "$SIGNER_ACCOUNT"
jq -e --argjson chain "$EXPECTED_CHAIN_ID" '.chainId==$chain and .value==0' "$TX" &&
cast send "$(jq -er .to "$TX")" --data "$(jq -er .data "$TX")" \
  --chain "$EXPECTED_CHAIN_ID" --from "$(jq -er .sender "$TX")" \
  --account "$SIGNER_ACCOUNT" --rpc-url "$RPC_URL"
```

保存交易哈希，检查回执成功，再查链确认。权限或实现已变更时应重新生成交易。不要提交旧文件或未经核对的 calldata。

## 4. 初始化及日常增删查改

### 批量初始化

参考 [示例清单](script/vendors.example.json) 编写 `$WORK/vendors.json`。每项只允许 `identity` 和 `origin`。从 Ops 的启用渠道选取这两个字段，按精确二元组去重。同一厂商两个不同 origin 分别授权，同一对被多个渠道共享时只写一次。不要复制完整 Ops 响应。所有写入链上的内容都会公开。

```bash
ops init "$WORK/vendors.json" >"$WORK/batch.json"
jq '{skipped,transactions: [.transactions[] | {sender,to,method,args}]}' "$WORK/batch.json"
# 例如取出第 1 笔，按第 3 节提交。对其余交易依次执行，索引从 0 开始
jq -e '.transactions[0]' "$WORK/batch.json" >"$WORK/tx.json"
# 所有交易最终确认后
ops check "$WORK/vendors.json" --finalized
```

批量生成会跳过已启用项，遇到已禁用项、重复条目或非法输入时整批拒绝生成。每笔都是独立交易，中途失败可核对回执后重跑 init。空交易数组表示没有需要新增的项。清单未列出的已有授权不会被删除。check 全部通过时返回 authorized 数量，缺失或禁用时返回失败的行号，从 0 开始。它只检查清单是否被覆盖，额外授权用 list 复核。

### 查看、新增、移除、恢复

例如要移除一个授权，先查询、核对后生成交易。第 3 节的单签示例或多签钱包均可提交。

```bash
ID=demo
ORIGIN=https://api.example.com/v1
ops list --finalized
ops remove "$ID" "$ORIGIN" >"$WORK/tx.json"
jq '{sender,to,method,args}' "$WORK/tx.json"
```

下表每行独立使用。写操作在命令后追加 `> "$WORK/tx.json"`，按第 3 节提交并确认，再进行下一项操作。示例中 `ID=demo`，`ORIGIN=https://api.example.com/v1`，实际操作请使用 Ops 配置的精确值。

| 目的 | 命令 | 签名人 |
|---|---|---|
| 查询全部及启用状态 | `ops list --finalized` | 无 |
| 仅看启用项 | `ops list --finalized \| jq '.vendors[] \| select(.enabled)'` | 无 |
| 添加并立即授权新地址 | `ops add "$ID" "$ORIGIN"` | Publisher |
| 移除白名单授权 | `ops remove "$ID" "$ORIGIN"` | Publisher |
| 紧急禁用 | `ops disable "$ID" "$ORIGIN" --guardian` | Guardian |
| 恢复已禁用项 | `ops enable "$ID" "$ORIGIN"` | Publisher |

`remove` 和 `disable` 都调用 disableVendor，历史记录保留，不能物理删除。启用、禁用和恢复会影响共享同一授权的所有渠道。已存在的记录不能重复添加。修改 identity 或 origin 时先添加新组合，最终确认并验证业务切换成功后再禁用旧组合。泄露密钥时应另行轮换凭证。

```bash
# 单项核对，预期新增或恢复后为 true，移除后为 false
cast call "$REGISTRY" 'isAllowed(string,string)(bool)' "$ID" "$ORIGIN" \
  --block finalized --rpc-url "$RPC_URL"
```

脚本对新增项采用保守校验，identity 长度 1–50，只允许小写字母、数字和单个分隔连字符。origin 使用 HTTPS 域名及基础路径，路径段仅接受字母、数字和 `._~-`，不能有尾斜杠、端口、IP、查询参数或密钥。合约和 Egress 仍分别执行自己的检查。

### 业务生效

首次上线前对所有启用渠道执行 check。将链 ID、**代理地址**、可信 RPC 和刷新周期填入对应环境的 [VendorRegistry 配置](README.md#接入受管-egress)，再构建镜像。白名单不会自动注入 Key、上架模型或更新 PC Trust 审批。新增模型另按 [管理接口手册](../ADMIN.md) 操作，Router 发现需要额外时间。

日常变更需等待链上最终确认和下一次刷新，默认刷新间隔 60 秒。RPC 故障期间只能使用尚未到期的授权，默认最迟在区块时间和读取时间中较早者之后 5 分钟失效。过期时新推理返回 503，成功刷新后按链上授权恢复。建议配置独立备用 RPC，监控刷新失败和授权截止时间，详见[时效配置](README.md#接入受管-egress)。禁用不会中断已发给上游的请求，也不会自动隐藏目录。计划下线时先移除业务路由，更新启动配置，再禁用白名单。紧急情况可先禁用并同时停用业务路由。重启前请再次核对名单，启动配置仍引用未授权的启用项会导致无法就绪。

## 5. 权限交接

已在部署时填入最终地址的团队只需交付第 2 节的材料，接管人独立运行 verify 和 list 即可。更换管理钱包时先确认新地址能在目标链发起交易，交接期间暂停其他提名和升级。保留旧角色地址及所有交易回执。

### Publisher 和 Guardian

由当前 Publisher 提名，候选钱包接受后才会生效。在每一行生成交易后，分别按第 3 节提交并等待成功。若两者都换，建议先完成 Guardian 交接。以下 NEW_GUARDIAN、NEW_PUBLISHER 要先设置为核对过的地址。

```bash
OLD_GUARDIAN="$GUARDIAN"
OLD_PUBLISHER="$PUBLISHER"
ops propose guardian "$NEW_GUARDIAN" >"$WORK/propose-guardian.json"
# 现任 Publisher 提交成功后，由新 Guardian 签署下面生成的交易
ops accept guardian "$NEW_GUARDIAN" >"$WORK/accept-guardian.json"
# 接受交易确认后才更新配置
export GUARDIAN="$NEW_GUARDIAN"

ops propose publisher "$NEW_PUBLISHER" >"$WORK/propose-publisher.json"
# 现任 Publisher 提交成功后，由新 Publisher 签署下面生成的交易
ops accept publisher "$NEW_PUBLISHER" >"$WORK/accept-publisher.json"
# 接受交易确认后才更新配置
export PUBLISHER="$NEW_PUBLISHER"
```

接受前需要撤回时，现任 Publisher 用 `ops cancel guardian` 或 `ops cancel publisher` 生成取消交易并提交。候选人先接受则无法再撤回。脚本不覆盖未完成的提名，并拒绝将部署地址、代理相关合约或已有时间锁权限的地址作为新角色。可随时查看当前状态。

```bash
for name in publisher guardian pendingPublisher pendingGuardian; do
  cast call "$REGISTRY" "$name()(address)" --rpc-url "$RPC_URL"
done
```

### Upgrade Governor

该角色同时持有提议、取消和执行权限。当前治理钱包通过时间锁提交一组普通调用，依次向新地址授予三项权限，再撤销旧地址的三项权限，六次调用在同一笔执行交易中全部成功或全部回滚。不会转移时间锁的自管理权。新治理地址不需要上链接受，**填错不可控地址可能永久失去升级能力**。先独立验证新钱包的签名能力，检查并清理不再需要的待执行提案。

1. 设置 NEW_GOVERNOR，生成计划。保存盐和交易文件。旧治理钱包核对新地址、时间锁、六次调用和操作 ID 后提交 scheduleBatch。等待该笔交易确认才开始计时。

```bash
OLD_GOVERNOR="$UPGRADE_GOVERNOR"
SALT="0x$(openssl rand -hex 32)"
ops schedule-governor "$NEW_GOVERNOR" "$SALT" >"$WORK/handover.json"
OP=$(jq -er .operation "$WORK/handover.json")
cast call "$TIMELOCK" 'getTimestamp(bytes32)(uint256)' "$OP" --rpc-url "$RPC_URL"
```

2. 出现异常时，执行前用 `ops cancel-operation "$OP"` 生成取消交易，由旧治理钱包提交。正常交接需等待时间锁到期，初始为 48 小时。确认角色、实现和其他提案没有意外变化。用相同参数生成执行交易，由**旧治理钱包**提交 executeBatch。

```bash
# 若更换终端，可从计划的 .args[4] 恢复 SALT，从 .successor 恢复 NEW_GOVERNOR
ops execute-governor "$NEW_GOVERNOR" "$SALT" "$OP" >"$WORK/execute-handover.json"
# 提交执行交易后，确认以下结果为 true
cast call "$TIMELOCK" 'isOperationDone(bytes32)(bool)' "$OP" --rpc-url "$RPC_URL"
export UPGRADE_GOVERNOR="$NEW_GOVERNOR"
```

3. 更新本机配置和共享的地址记录。等待最终确认，复查旧地址无残余权限，核对厂商列表。仅传入本次已完全退出的旧地址。将相同材料交接给新持有人复核。

```bash
ops verify --finalized --artifact "$WORK/$CURRENT_IMPLEMENTATION.json" \
  --former "$OLD_PUBLISHER" --former "$OLD_GUARDIAN" --former "$OLD_GOVERNOR"
ops list --finalized
```

## 6. 操作失败时

| 现象 | 处理 |
|---|---|
| 链、实现或时间锁不匹配 | 停止签名。核对环境配置、回执和最近一次升级，不能靠更改期望值来消除错误 |
| verify 报角色错误 | 核对现任、待接任、旧钱包和时间锁授权事件。部署者如果暂时兼任管理角色，需交接完成后再做无权限验收 |
| init 拒绝已禁用项 | 复核撤销原因，确需恢复时单独 enable。清单中缺少的项不会被自动禁用 |
| cast 模拟失败或 finalized 未同步 | 核对 RPC 支持、最新确认高度、签名角色、提名状态、时间锁及操作 ID。不要跳过模拟强行发交易 |
| 交易已发但业务未生效 | 分别检查回执、finalized 授权、TeeTLS 白名单刷新日志、启动配置及 Router 模型同步 |
