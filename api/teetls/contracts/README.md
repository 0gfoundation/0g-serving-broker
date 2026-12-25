# TeeTLS 厂商白名单

每个环境部署独立的 TeeTLSVendorRegistry。合约公开保存 identity、origin 和 enabled。授权键为 `keccak256(abi.encode(identity, origin))`。同一身份可添加多个地址，每个地址独立启停。相同身份和地址的所有渠道共享一条授权。渠道名、模型、价格、认证信息和密钥不参与授权。链上历史永久公开，禁止在地址中包含任何凭证。

## 本地验证

需要 Foundry（forge、cast、anvil）、Solidity 0.8.30、Python 3 和 Broker 使用的 Go 工具链。进入 api/teetls/contracts 后运行以下命令。

```sh
./script/test-local.sh
```

脚本执行 Solidity 单测和模糊测试，在回环地址启动独立 Anvil，使用部署脚本创建合约并授权两个测试地址。Go 测试通过本地 HTTPS 访问 Anvil，执行启动、禁用、重新授权和实际 Egress 路由检查。出口使用测试传输层拦截，不访问厂商。退出时停止本地链。运行所有 TeeTLS 回归测试可在 api 下执行 `go test -race ./teetls/...`。

## 部署

使用目标链的可信 RPC 和已配置的 Foundry 加密账户。设置 RPC_URL、DEPLOYER_ACCOUNT、EXPECTED_CHAIN_ID、PUBLISHER 和 GUARDIAN。后两项为非零地址，建议分开，正式发布权限由多签管理。部署者不会自动拥有管理权。脚本拒绝错误的 Chain ID。

```sh
# 先模拟。确认链、部署者、管理地址和费用后再添加 --broadcast 执行。
forge script script/Deploy.s.sol:Deploy --rpc-url "$RPC_URL" --account "$DEPLOYER_ACCOUNT"
```

从广播结果取得合约地址并设置 REGISTRY。核对部署和管理权限。

```sh
cast code "$REGISTRY" --rpc-url "$RPC_URL"
cast call "$REGISTRY" 'publisher()(address)' --rpc-url "$RPC_URL"
cast call "$REGISTRY" 'guardian()(address)' --rpc-url "$RPC_URL"
cast call "$REGISTRY" 'getAllVendors()((string,string,bool)[])' --rpc-url "$RPC_URL"
cast call "$REGISTRY" 'getEnabledVendors()((string,string,bool)[])' --rpc-url "$RPC_URL"
```

新部署的合约列表为空。Publisher 逐条执行 addVendor，新增即启用。identity 取 Ops 的公开身份，最长 50 字节，与 TeeTLS 和 Router 的限制一致。origin 取确切 HTTPS 地址及基础路径（例如 https://a.example/v1），大小写和路径逐字匹配。不要使用 base_url、渠道名或完整推理 URL 代替它们。

```sh
# 单签示例。多签通过钱包提交相同的方法和参数。
cast send "$REGISTRY" 'addVendor(string,string)' "$IDENTITY" "$ORIGIN" --rpc-url "$RPC_URL" --account "$PUBLISHER_ACCOUNT"
cast call "$REGISTRY" 'isAllowed(string,string)(bool)' "$IDENTITY" "$ORIGIN" --block finalized --rpc-url "$RPC_URL"
```

Publisher 或 Guardian 可执行 disableVendor(string,string)，只有 Publisher 可以执行 enableVendor(string,string)。修改地址时先添加新地址并等待最终确认，再切换配置，最后禁用旧地址。禁用保留历史条目。转移角色时由 Publisher 调用 proposePublisher 或 proposeGuardian，候选地址执行对应的 acceptPublisher 或 acceptGuardian。传入零地址可取消提名。

## 接入受管 Egress

在镜像内的 line.json 顶层增加 VendorRegistry。以下为格式示意，请换成已部署的地址和该环境的可信 RPC，禁止使用环境变量覆盖。RPC 需要支持 finalized 和按区块号读取合约。

```json
{
  "VendorRegistry": {
    "ChainID": 16602,
    "Address": "<deployed-registry-address>",
    "RPCs": ["https://evmrpc-testnet.0g.ai"],
    "RefreshSeconds": 60
  }
}
```

- 启用 ChatModels 的实例必须配置该项。发布时 configure check 离线校验链 ID、合约地址、RPC 和刷新间隔。默认模式下 Egress 在监听前校验全部启用渠道，包括没有本地模型的渠道。启用运行时管理后，Shell 在启动时发起全量检查，随后定期刷新。Egress 只允许通过私有 socket 使用固定的合约和 RPC 查询授权。通过校验并建立凭证会话前不转发推理。缺少配置、读取失败或任一启用项没有授权都会阻止服务就绪。旧式静态 Vendors 配置不能同时接收 TEETLS_UPSTREAMS。
- 刷新间隔可设为 1 到 240 秒，省略或 0 时默认 60 秒。每次在同一 finalized 区块批量检查，最多配置 4 个 HTTPS RPC，按顺序尝试，每个超时 5 秒。明确的拒绝不会触发换节点重试。信任所配置的 RPC，不在 CVM 内验证区块共识。
- 渠道来源默认为环境变量。启用管理接口后也允许临时新增。只有启用、有已上架模型且通过授权的路由才能使用。新增渠道（含禁用项）、换 Key、重新启用和扩展生效模型路由均需授权。已经撤销的其他渠道保持暂停，允许逐个下架。正常撤销生效需等待交易最终确认和下次刷新。管理模式下，Shell 拒绝未授权渠道的新请求，Egress 拦截尚未通过出站检查的请求，不中断已发送的请求。快照没有时间有效期。按 RPC 顺序读取节点可见的最新 finalized 区块，不接受低于已观察高度的快照。遇到落后节点会尝试备用节点。Egress 在进程内记录最高已验证高度，包括厂商预检被拒、dry run 和刷新回包丢失的情形。Shell 单独重启时仍受这个高度约束。重置会话和更新渠道凭证时，Egress 会核对准入检查的区块高度。若期间已读到更高区块，Egress 拒绝写入，保留当前状态。旧会话迟到的刷新仍可撤销相同渠道、身份和地址的授权，不能恢复授权。
- 运行中遇到超时、RPC 不可用、节点落后或刷新结果无效时，默认模式与管理模式都沿用各自上一次验证成功的结果。已撤销的渠道不会因读取失败恢复，其他已授权渠道继续服务。**持续读取失败会推迟新撤销的生效时间，且没有最长等待时间。** 请监控刷新失败日志。有效的全量拒绝仍会停用所有对应渠道。新增厂商、换 Key 和重新启用厂商必须实时查链成功，查询失败返回 503。模型操作使用本地授权快照。Egress 拒绝不可用路由时返回 HTTP 503。Shell 和 New API 的模型目录由启动配置和运行时编辑决定，撤销不会自动下架模型。
- 管理模式可在 line.json 顶层设置 `ControlTimeoutSeconds`，控制 Shell 的内部管理调用和 Egress 控制接口写超时。省略或设为 0 时使用 150 秒，显式范围为 25 到 3600 秒，覆盖最多 4 个 RPC 共 20 秒的查询预算。已鉴权的管理接口 HTTP 写超时为两次内部调用预算加 60 秒，默认 360 秒。推理超时 `TimeoutSeconds` 独立配置。
- 重新部署前，先在链上核对所有启用项。白名单合约本身不会修改任何 CVM 配置或授予 PC Trust Compose 审批。
