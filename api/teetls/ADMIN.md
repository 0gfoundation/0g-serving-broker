# TeeTLS 运行时管理接口使用指南

用于管理**单个 TeeTLS 实例**的厂商渠道、模型和价格。适用于受管的同步 Chat Completions，包括流式响应。只需查排空状态或执行蓝绿切换时，直接看[排空操作](#排空操作)。

**第一次操作先记住三件事。**

- 修改只对目标实例生效。其他实例不会收到更新。重启 Shell 或重建 CVM 会恢复部署配置，旧 Key 可能被重新使用，已下架的模型也可能重新上线。需要长期保留时，同步更新[部署源](#持久化与回退)。
- 写入成功后，Shell 按新配置处理新请求。Router 还要同步目录和价格。上线以[目标线路验证](#如何验证生效)为准，不能只看管理接口的 200。
- 同一条记录每次只做一种变更。先读配置，检查影响范围，用当前版本预检，再提交。超时或 503 后先[查明状态](#失败处理)，不要自动重试。

| 想做的事 | 调用哪个接口 | 成功后还要确认什么 |
| --- | --- | --- |
| [查看当前配置](#读取配置) | `GET /internal/config` | 核对实例、版本、授权和未确认的价格 |
| [新增渠道、换 Key、启停渠道](#厂商渠道) | `PUT /internal/vendors/{channel}` | 检查关联模型，用小请求验证 Key |
| [新增模型、上下架、改价](#模型和价格) | `PUT /internal/models/{model}@{identity}` | 核对 TeeTLS 目录、Router 线路和用户侧价格 |
| [查询、进入或取消排空](#排空操作) | `GET /internal/drain-status`、`PUT /internal/drain`、`DELETE /internal/drain` | 使用独立权限，另查在途请求、证明和对账 |

配置接口没有单条 GET、PATCH、DELETE、批量提交或跨实例同步。下架用 `enabled: false`，记录仍占容量。每实例最多 **100 个渠道、100 个模型别名**，包括停用项。

首次添加模型时，先[准备终端](#示例环境)，再[读取配置](#读取配置)。若目标渠道已存在且启用，直接[新增模型](#新增模型)，无需再次提交 Key。否则先[新增渠道](#新增渠道)或[恢复渠道](#换-key-或停用渠道)。最后[验证生效](#如何验证生效)。

## 调用前准备

1. 确认目标 CVM 的 App ID、独立 HTTPS 地址和可信部署。直接访问 Shell 根地址，不带 `/v1`，不要经过 Router、共享负载均衡或未知的 TLS 终止点。管理请求含厂商凭证，禁止记录请求体、Authorization 或完整配置。
2. 管理默认关闭。部署时使用 [render.py](deploy/managed/render.py) 的 `--enable-admin`，配置 `ChatModels` 和 [VendorRegistry](contracts/README.md)。清单会让 Shell 和 Egress 启用 `TEETLS_RUNTIME=1`，让 Configure 常驻，仅给 Shell 注入 `TEETLS_ADMIN_TOKEN`。需部署端支持这个 Secret。令牌至少 32 字节，建议使用 32 个随机字节的十六进制编码，独立于其他令牌。管理和业务共用端口，建议在入口限制管理来源。
3. 准备目标环境的权限。三条配置接口都只接受一个 `Authorization: Bearer <TEETLS_ADMIN_TOKEN>`。READ 不能读取管理配置，ADMIN 也不能替代 LINE 做推理。不要向运维人员分发 New API 管理凭证。

### 示例环境

下面的命令使用 **Bash、curl 7.76+ 和 jq**，在同一个可信的交互式终端按需执行。所有地址、模型和价格都是示例，先替换为获批值。示例隐藏令牌输入，通过管道传密钥，不加载 curl 配置文件，不自动重试或跟随重定向。不要打开 shell 跟踪、curl 调试或终端录制。每步确认成功再继续，尤其不要整篇顺序执行。

```bash
set +x
set -o pipefail
SHELL_URL='https://teetls.example.invalid'
ROUTER_URL='https://router.example.invalid'
read -rs -p 'TeeTLS ADMIN token: ' ADMIN_TOKEN; printf '\n'

# 第一个参数是令牌变量的名称，令牌值不进入 curl 命令行。
shell_api() {
  local token_name=$1 path=$2
  shift 2
  [[ -n ${!token_name} ]] || { echo '缺少令牌' >&2; return 1; }
  curl -q -sS --fail-with-body --proto '=https' --connect-timeout 10 --max-time 380 \
    -H @<(printf 'Authorization: Bearer %s\n' "${!token_name}") \
    "$@" "$SHELL_URL$path"
}

# 读取一份快照，同时保留带双引号的版本。失败后禁止沿用旧版本。
read_config() {
  unset CFG ETAG
  CFG=$(shell_api ADMIN_TOKEN /internal/config) || { echo "$CFG" >&2; return 1; }
  ETAG=$(jq -ce '.version | select(type == "string" and length > 0)' <<<"$CFG") || return 1
}

# 请求体从标准输入读取。预检与实写分别调用，末行显示 HTTP 状态。
put_config() {
  [[ -n ${ETAG:-} ]] || { echo '请先执行 read_config' >&2; return 1; }
  shell_api ADMIN_TOKEN "$1" -X PUT -H 'Content-Type: application/json' \
    -H "If-Match: $ETAG" --data-binary @- -w '\nHTTP %{http_code}\n'
}
```

### 读取配置

```bash
read_config && jq . <<<"$CFG"
```

成功返回 `HTTP 200`、响应头 `ETag: "68c48e64-1435-4e17-9b8f-109a197b895c"` 和以下结构。实际响应包含当前实例全部记录，**不会返回厂商 API Key**。

```json
{
  "version": "68c48e64-1435-4e17-9b8f-109a197b895c",
  "vendors": {
    "example-chat": {
      "identity": "example",
      "origin": "https://api.example.invalid/v1",
      "auth_type": "bearer",
      "enabled": true
    }
  },
  "models": {
    "chat-v1@example": {
      "channel": "example-chat",
      "upstream_model": "vendor-chat-v1",
      "enabled": true,
      "pricing": {"ratio": 1, "completion": 3},
      "capabilities": ["tools"]
    }
  },
  "authorized": {"example-chat": true},
  "registry": {
    "example-chat": {
      "height": 123456,
      "block_time": "2026-12-01T12:00:00Z",
      "read_at": "2026-12-01T12:00:20Z",
      "expires_at": "2026-12-01T12:05:00Z",
      "allowed": true
    }
  }
}
```

| 字段 | 如何理解 |
| --- | --- |
| `version` | 全实例配置版本。每次正式写成功都会更新，即使修改的是另一个渠道。重启也会换版本。 |
| `vendors`、`models` | 分别以渠道名、完整模型别名为键。两个 `enabled` 都为 true 才进入 Shell 的服务目录。 |
| `authorized` | Shell 当前有效的渠道授权。链上拒绝或快照到期都会显示 false。停用渠道仍可能显示 true。配置版本不随授权刷新而变化。 |
| `registry` | 各渠道最近一次已应用的区块高度、区块时间、读取时间、截止时间和当时的链上结果。过期后 `allowed` 可能仍为 true，请以 `authorized` 判断当前授权。 |
| `unconfirmed_prices` | 可选。按别名列出尚未确认的目标价，结构与 `pricing` 相同。 |
| `unverified_baseline` | 可选。值为 true 表示启动基准价尚未通过 New API 公开报价验证。详见[失败处理](#失败处理)。 |

### 两个 PUT 的共同规则

- 只提交对应的一条完整记录，不要提交整个 GET 响应。使用 JSON，显式指定布尔型 `enabled`，不传未知或重复字段。请求体上限 64 KiB。路径直接写 `@` 和合法的 `/`，不要写 `%40`、`..` 或 `//`。
- 只发一个 `If-Match`，值为 GET 的 ETag，**保留双引号**。示例使用响应体中的 `version` 构造等价值。两个操作员同时写，先提交者成功后，旧版本会收到 412。
- 预检只允许追加 `?dry_run=true`。正常实写去掉查询串，删除已有价格规则时单独使用 `?confirm_price_removal=true`。不能写 `?dry_run=false`。GET 不带参数。预检检查版本和输入，必要时查链，不向 New API 写入、不测试 Key、不调用模型，也不锁定版本或保证实写成功。
- 两种成功响应均为 HTTP 200，响应头 ETag 与返回版本对应。预检返回当前版本，实写返回新版本。**下个操作前重新执行 `read_config`**，示例函数不会自动更新本地快照。

```json
{"dry_run":true,"version":"68c48e64-1435-4e17-9b8f-109a197b895c"}
```

```json
{"dry_run":false,"version":"62ea501c-90c6-4d65-b6a4-419fb8b850a8"}
```

## 厂商渠道

`PUT /internal/vendors/{channel}`。一个渠道绑定一套上游地址、认证方式和 Key。多个渠道可以属于同一个厂商，模型别名用厂商身份区分，每个别名只走一个渠道。

| 参数 | 要求 | 已有渠道能否修改 |
| --- | --- | --- |
| 路径 `channel` | 最长 44 字节，使用小写字母和数字，段间用单个 `-` 分隔，保留名 `0g-pc` 不可用 | 换名会创建另一条记录 |
| `identity` | 必填，公开厂商身份，命名规则同渠道，最长 50 字节。必须和链上记录、模型的 `@` 后缀一致 | 否 |
| `origin` | 必填，最长 512 字节。与链上授权逐字匹配的 HTTPS 域名及基础路径。禁止 IP、端口、凭证、查询、片段、转义路径或结尾斜杠 | 否 |
| `auth_type` | 必填，`bearer` 或 `x-api-key`。只填写认证类型 | 否 |
| `enabled` | 必填，`true` 或 `false`，控制本渠道全部模型 | 可以，启停时省略 `api_key` |
| `api_key` | 新增必填，即使初始停用也要传。原始值为 16–8192 字节可打印 ASCII，不含空格，不加 Bearer 前缀。不要填 null | 可以，单独换 Key，保持 `enabled` 不变 |

示例 `origin` 为 `https://api.example.invalid/v1` 时，请求转到 `https://api.example.invalid/v1/chat/completions`。不要把完整推理路径填入 `origin`。若部署用了 `UniqueIdentities`，保留身份与同名渠道必须一一对应。已有渠道以 GET 返回的键为准。

### 新增渠道

先确认目标环境的 `identity + origin` 已在链上启用并最终确认。下面假设 `example-chat` 尚不存在。**对已有渠道执行带 Key 的 PUT 会换掉它的 Key。** 只有新增时才可同时提供初始启用状态和 Key。

```bash
CHANNEL='example-chat'
VENDOR='{"identity":"example","origin":"https://api.example.invalid/v1","auth_type":"bearer","enabled":true}'
read_config && jq -e --arg ch "$CHANNEL" '.vendors | has($ch) | not' <<<"$CFG"
```

上一步必须返回 `true`。使用这个函数让密钥只在输入和传输时出现，预检和实写分别提示输入。只在已核实的终端运行，不要单独打印含 Key 的 JSON。

```bash
put_vendor_key() {
  local secret
  IFS= read -rs -p '上游 API Key: ' secret </dev/tty || return 1
  printf '\n' >&2
  printf '%s' "$secret" | jq -Rs --argjson v "$VENDOR" '$v + {api_key: .}' |
    put_config "/internal/vendors/$CHANNEL$1"
}
put_vendor_key '?dry_run=true'
```

确认预检 200 后，使用同一个 Key 正式提交。新增渠道本身不会创建模型，也不会向厂商发请求。

```bash
put_vendor_key ''
```

### 换 Key 或停用渠道

将 `CHANNEL` 设为 GET 返回的渠道名，先读取现有配置和所有依赖该渠道的模型。换 Key 时需先在终端定义[上面的函数](#新增渠道) `put_vendor_key`，不要执行新增示例里的写入命令。以下操作按需选一种。

```bash
read_config &&
  VENDOR=$(jq -ce --arg ch "$CHANNEL" '.vendors[$ch] // error("unknown channel")' <<<"$CFG") &&
  jq --arg ch "$CHANNEL" '.models | with_entries(select(.value.channel == $ch))' <<<"$CFG"
```

- **换 Key** 沿用上面的 `VENDOR`，依次执行 `put_vendor_key '?dry_run=true'` 和 `put_vendor_key ''`。预检和实写只检查格式和授权。错误但格式合法的 Key 也可能返回 200，后续真实推理才失败。先保留可回退的旧凭证，确认新 Key 可用并更新持久来源后再撤旧 Key。
- **停用渠道** 使用下面两条命令，逐条检查结果。恢复时重新读取记录，将 `false` 改为 `true`，Egress 会复用已有 Key。渠道下所有 `enabled: true` 的模型都将随之恢复，原先单独下架的模型仍保持下架。

```bash
jq '.enabled = false' <<<"$VENDOR" | put_config "/internal/vendors/$CHANNEL?dry_run=true"
# 仅在上一步 HTTP 200 且确认影响范围后执行
jq '.enabled = false' <<<"$VENDOR" | put_config "/internal/vendors/$CHANNEL"
```

### 白名单与可用性

新增渠道、换 Key、重新启用渠道时实时查询链上最新可读的 `finalized` 授权。模型操作使用本地授权快照。`VendorRegistry.RefreshSeconds` 默认为 60 秒，可设 1–240 秒。默认拒绝超过 120 秒的旧区块并尝试备用 RPC。若所有 RPC 都失败，只有先前验证且未过期的渠道可以继续接收新请求。授权从区块时间和成功读取时间中较早者算起，默认最多 300 秒。详见[授权时效配置](contracts/README.md#接入受管-egress)。

到期后新增或重新上架需要有效授权的模型会返回 503 和 `registry_unavailable`。仍可停用渠道和下架模型。下一轮成功刷新会自动恢复仍获授权的渠道，无需重启。单独更新某个渠道不会延长其他渠道的授权。

撤销授权不会自动删除目录里的模型。Shell 看到撤销后拒绝新请求，返回 503 和 `vendor_unavailable`。Egress 也会拦截尚未通过出站检查的请求。紧急止损时在相关实例上主动停用渠道，同时处理链上授权和凭证。不要只等定时刷新。

## 模型和价格

`PUT /internal/models/{model}@{identity}`。例如 `chat-v1@example` 是 TeeTLS 接收的别名，`example-chat` 是内部渠道，`vendor-chat-v1` 是真实发给厂商的名称。Router 按基础模型和厂商身份识别该线路。

| 参数 | 要求 | 已有模型能否修改 |
| --- | --- | --- |
| 路径 `model@identity` | 总长最多 128 字节。基础名最多 100 字节，首字符为英文字母或数字，其余还可用 `._:/+-`。忽略大小写后必须唯一。`identity` 必须与目标渠道相符 | 换名会创建新记录 |
| `channel` | 必填，GET 中存在的渠道名 | 否 |
| `upstream_model` | 必填，最长 255 字节，首字符为英文字母或数字，其余还可用 `._:/+@-`。同渠道不能指向会被再次映射的别名，停用项也参与检查 | 否 |
| `enabled` | 必填。停用时仍须提交原价格和映射 | 可以，启停与调价分两次提交 |
| `pricing.ratio` | 必填数字，输入倍率 | 可以 |
| `pricing.completion` | 必填数字，输出相对输入的倍率。`ratio` 和 `ratio × completion` 都须有限且至少为 `2.5e-10` | 可以 |
| `pricing.cache_divisor` | 可选。整数 0 表示无折扣，N ≥ 2 表示命中价为输入价的 1/N。与 `cache_read` 二选一 | 可以 |
| `pricing.cache_read` | 可选。分数字符串，介于 0 和 1 之间，例如 `"299/2995"` | 可以 |
| `pricing.cache_write` | 可选。默认缓存写入倍率，大于 1 且小于 100，例如 `"5/4"` | 可以 |
| `pricing.cache_write_1h` | 可选。1 小时缓存写入倍率，范围同上，例如 `"2/1"`。需同时配置 `cache_write` | 可以 |
| `pricing.tiers` | 可选。按整次请求的输入 token 数选档，详见下例 | 可以 |
| `capabilities` | 可选字符串数组。仅可用 `tools`、`tool_choice`、`response_format`，不可重复。声明 `tool_choice` 也要声明 `tools` | 否，原来有就要原样带上，顺序不限 |

受管 `teetls` 分组倍率为 1。每百万 token 的基础美元报价为输入 `2 × ratio`、输出 `2 × ratio × completion`。例如 `ratio=1`、`completion=3` 表示输入 $2、输出 $6。不要直接填每百万 token 的美元单价。用户实际扣费还受 Router 侧价格策略影响。

### 缓存和阶梯价格

以下是完整的 `pricing` 示例。旧配置只包含 `ratio` 和 `completion` 时仍按基础价计费。**PUT 会替换整个 pricing**，请求删除已有价格规则需要显式确认。单改基础价时请保留其余字段。缓存和阶梯字段不接受 `null`、空字符串或重复字段（含大小写变体）。取消规则时省略对应字段，按下文步骤预检并确认。

```json
{
  "ratio": 1,
  "completion": 3,
  "cache_divisor": 10,
  "tiers": [
    {"max_in": 32000, "in": "1", "out": "1"},
    {"max_in": 0, "in": "2", "out": "3/2"}
  ]
}
```

- `max_in` 包含上界，前面的正整数上界严格递增且最多 100,000,000，最后一档必须显式填 0 表示无上限。共 2–8 档。`in` 和 `out` 用整数字符串或分数字符串，倍率至少 1 且小于 100。分数用正整数分子和分母。写入与阶梯倍率的分子和分母各最多 3 位。全部能力和价格标签合计上限为 255 字节。
- Router 先按含缓存的总输入选一档，再对命中部分应用该档输入价的折扣。上例在 32,000 token 时每百万输入、输出、缓存读取为 $2、$6、$0.20，32,001 token 时整次请求为 $4、$9、$0.40。
- 极小的缓存单价可能在 Router 公开目录中舍入为 0，实际仍会扣费。例如 `ratio=1`、`cache_divisor=9007199254740993` 时，1,000 个全部命中的输入 token 仍可能收取 1 微美元。请核对价格标签和账单，不能据此判断免费。
- Router 从 `/api/pricing` 的 `tags` 读取 `cache:`、`cacher:`、`cachew:`、`cachew1h:` 和 `tiers:`。若同时出现整数兼容值和精确分数，优先使用 `cacher:`。写入加价还需 Router 开启 `features.cache_write_premium`。New API 本地账本只同步基础倍率、缓存读取和默认写入倍率，阶梯与分时写入价以 Router 账单为准。
- 检查普通和流式响应中的 `usage.prompt_tokens_details.cached_tokens`。价格配置不会让厂商自动命中缓存，也不会补出缺失的用量。核对阈值前后、命中和未命中的 Router 账单。

### 新增模型

先确认 Router 的模型注册表 `models.yaml` 能解析目标基础名。如果线路带 `ModelSuffix`，按追加后缀的名称检查注册和长度。以下示例假设渠道已启用、已获授权，别名尚不存在。能力声明供 Router 筛选，不能让上游获得原本不支持的能力。

```bash
CHANNEL='example-chat'
ALIAS='chat-v1@example'
MODEL='{"channel":"example-chat","upstream_model":"vendor-chat-v1","enabled":true,"pricing":{"ratio":1,"completion":3},"capabilities":["tools"]}'
read_config && jq -e --arg ch "$CHANNEL" --arg a "$ALIAS" \
  '.vendors[$ch].enabled and .authorized[$ch] and (.models | has($a) | not)' <<<"$CFG"
```

上一步返回 `true` 后再操作。希望分阶段上线时，可先设 `enabled: false`。即使模型停用，正式新增仍会写 New API、校验报价并占用别名。该模型启用前无法通过 Shell 做真实推理。

```bash
put_config "/internal/models/$ALIAS?dry_run=true" <<<"$MODEL"
# 确认 HTTP 200 后再执行
put_config "/internal/models/$ALIAS" <<<"$MODEL"
```

### 调价、下架或恢复模型

将 `ALIAS` 设为 GET 返回的完整别名。从最新配置生成完整请求体，避免漏掉能力字段。下面默认调价到每百万 token 输入 2.40 美元、输出 7.20 美元。若只需下架，把 `EDIT` 改为 `'.enabled = false'`，恢复则用 `'.enabled = true'`。

```bash
EDIT='.pricing.ratio = 1.2 | .pricing.completion = 3'
read_config &&
  MODEL=$(jq -ce --arg a "$ALIAS" '.models[$a] // error("unknown alias")' <<<"$CFG") &&
  TARGET=$(jq -ce "$EDIT" <<<"$MODEL") &&
  jq -n --argjson old "$MODEL" --argjson new "$TARGET" '{old:$old,new:$new}'
```

核对差异后逐条提交。每次新操作都从上面的读取步骤开始。如果是计划下架，先准备替代线路并确认流量已切走。只停一个模型时不要停整个渠道。

```bash
put_config "/internal/models/$ALIAS?dry_run=true" <<<"$TARGET"
# 确认 HTTP 200 后再执行
put_config "/internal/models/$ALIAS" <<<"$TARGET"
```

调价预检返回原配置标签 `old_tags`、目标标签 `new_tags` 和待删除的规则字段 `removed_fields`。例如只提交基础倍率，可能看到以下结果。

```json
{"dry_run":true,"version":"68c48e64-1435-4e17-9b8f-109a197b895c","old_tags":"cache:50","new_tags":"","removed_fields":["cache_divisor"]}
```

**只有明确要取消这些规则时**，才用下面的命令代替普通实写。未确认时会收到 HTTP 409，配置版本和 New API 均不变。不要让脚本遇到 409 后自动补确认参数。

```bash
put_config "/internal/models/$ALIAS?confirm_price_removal=true" <<<"$TARGET"
```

把有效的 `cache_divisor` 改为 0、删除缓存读价、任一写价或整份阶梯都需要确认。检查范围包括待确认目标和最近观察到的有效报价。在 `cache_read` 与有效的 `cache_divisor` 间切换、替换倍率或调整阶梯内容不需要删除确认，仍要核对新旧标签。

**调价无需先下架。** Configure 更新这一别名的倍率和价格标签，回读 New API 的公开报价并校验标签。调价不等在途请求，也不会因验证失败自动停服。Router 按其已同步的价格扣费，在途请求和同步窗口内可能与 New API 的消费记录不一致。建议避开高峰，记录变更时间、旧价、新价和版本，核对窗口内的实际账单。

Shell 的 `/api/pricing` 按完整报价发布基础倍率和标签。正常调价期间保留原配置价，确认后一起切换。若返回 `price_unconfirmed`，Shell 只在输入倍率、输出倍率和标签完整匹配时展示待确认目标价。如果连续调价失败，New API 仍完整返回上一次已观察到的目标价，Shell 继续展示它。其余情况回退到已确认的配置价。即使看到完整目标价，也需重新 PUT 确认。New API 内部的选项仍可能只写入了一部分。

**删除最后一个标签时必须等调价成功。** New API 偶尔会漏返回全部标签，空值无法证明删除成功。Configure 会核对管理端记录和公开报价。若操作失败，Shell 保留已确认的价格。若启动基准价也未确认且公开报价与基准价不符，Shell 暂时跳过该模型。

## 如何验证生效

| 操作 | 目标 TeeTLS 实例 | 经 Router 或 Gateway 访问 |
| --- | --- | --- |
| 新增渠道或换 Key | Egress 确认写入后用于后续出站。已发出的请求继续使用发送时的凭证检查响应 | 单纯换 Key 不需要等目录同步。新增渠道还要配置模型 |
| 新增或启用模型 | 新增经 New API 确认后才发布。模型和渠道都启用才可见，真实推理还要求授权、Key、厂商模型均有效 | 需等 Worker 成功同步并满足 Router 注册、健康和路由条件 |
| 停用模型或渠道 | Shell 从目录隐藏对应别名并拒绝后续新请求，普通停用不取消已接收的请求 | 同步前仍可能选中旧记录，请求到达 Shell 会被拒绝，可能出现 403。没有可用替代线路时用户会受影响 |
| 调价 | 成功表示对应 New API 报价已经回读确认 | Router 同步后的新选路才使用新报价。调价前已选路的请求可能仍按旧价计费 |

当前 Router Worker 启动时同步一次，此后**每 60 秒尝试一次**，合并 TeeTLS 的 `/v1/models` 和 `/api/pricing`。健康情况下通常等下一轮同步和写库即可。通过 Gateway 查公开目录还可能命中默认 10 秒的目录缓存。这些时间都不是生效承诺。同步失败时可能保留旧记录并标记不健康，整个活跃集合为空时也可能跳过清理。**不要只等固定秒数就宣布切换完成。**

### 第一步，核对本实例

```bash
read_config && jq --arg a "$ALIAS" '
  .models[$a] as $m | $m.channel as $c |
  {version, model:$m, vendor:.vendors[$c], authorized:.authorized[$c],
   pending:.unconfirmed_prices[$a], baseline_unverified:.unverified_baseline[$a]}
' <<<"$CFG"

curl -q -fsS "$SHELL_URL/api/pricing" |
  jq --arg a "$ALIAS" '[.data[] | select(.model_name == $a) |
    {model_name,model_ratio,completion_ratio,tags,supported_endpoint_types}]'

# 仅持有 LINE 权限时运行
read -rs -p 'TeeTLS LINE token: ' LINE_TOKEN; printf '\n'
shell_api LINE_TOKEN /v1/models | jq --arg a "$ALIAS" '[.data[] | select(.id == $a)]'
```

上架后两份目录都应有且只有一条目标别名，价格和能力匹配，`authorized` 为 true，无待确认价格。下架后两份目录都应返回空的筛选结果，管理配置仍有原记录。匿名 `/api/pricing` 只显示已发布报价，不能用它确认下架模型的内部价格。

### 第二步，核对 Router 的目标线路

查 Router 使用的模型 ID，通常取 `@` 前的基础名。有 `ModelSuffix` 时手动加上。用目标实例的 `endpoint` 和 `provider_identity` 区分同名模型，必要时再核对线路的虚拟 `address`。

```bash
ROUTER_MODEL=${ALIAS%@*}
curl -q -fsSG "$ROUTER_URL/v1/providers" --data-urlencode "model=$ROUTER_MODEL" |
  jq --arg id "${ALIAS##*@}" --arg url "$SHELL_URL" '
    [.data[] | select(.provider_identity == $id and .endpoint == $url) |
      {address,endpoint,model_id,canonical_id,provider_identity,is_healthy,
       pricing_usd,supported_parameters}]'
```

核对 `canonical_id`、健康状态、能力和 `pricing_usd.prompt`、`pricing_usd.completion`、适用的 `pricing_usd.cached_prompt`（美元 **每 token**）及阶梯信息。下架只要求目标线路上对应记录消失，其他厂商可以继续提供同名模型。查不到预期记录时，依次检查线路 URL、`tee_enabled`、模型注册表、分组和 Worker 日志中的 `supply_line_fetch_failed`、`supply_line_model_unpriced`、`supply_line_model_unregistered`。

### 第三步，做一次最小验证

如有权限，可向目标 Shell 发一次小请求，验证实际凭证和映射。**会产生真实费用**，不自动重试，网络超时也可能已计费。使用厂商支持的输出上限字段。以下命令仅适用于接受 `max_tokens` 的模型。

```bash
jq -n --arg m "$ALIAS" '{model:$m,stream:false,max_tokens:8,
  messages:[{role:"user",content:"Reply OK"}]}' |
  shell_api LINE_TOKEN /v1/chat/completions -H 'Content-Type: application/json' \
    --data-binary @- -w '\nHTTP %{http_code}\n'
```

直连仅验证该实例。对外开放前，再经目标 Router/Gateway 路径验证目标厂商、加密请求与证明，核对实际命中线路和用量，避免把其他线路的成功当成此次变更成功。调价时可由 READ 权限持有人按 `X-Oneapi-Request-Id` 核对 `GET /api/log/?type=2&p=1&page_size=10&request_id=<ID>` 与 Router 账单。

## 失败处理

命中已启用的配置接口时，通常返回 HTTP 错误码和 JSON，例如 `HTTP 412` 配合 `{"error":"version_mismatch"}`。若只有空的 401/404 或网关错误，先查目标地址、管理开关及入口策略，不要尝试用业务令牌写配置。

| HTTP | `error` | 处理方式 |
| --- | --- | --- |
| 400 | `invalid_request`、`invalid_query` | 检查路径编码、重复 Content-Type、请求体大小和查询串 |
| 400 | `invalid_vendor`、`api_key_required`、`identity_mismatch` | 检查完整字段、首次提供 Key、身份选择器和保留名 |
| 400 | `invalid_model_or_price`、`model_alias_too_long` | 检查 JSON、显式 enabled、价格下限和别名总长度 |
| 400 | `invalid_model_configuration`、`model_mapping_conflict`、`invalid_catalog` | 检查渠道是否存在、身份后缀、能力、容量、别名冲突和二次映射 |
| 401 | `unauthorized` | 核对实例与 ADMIN 令牌，只发一个 Bearer 头 |
| 405 | `method_not_allowed` | 检查方法，GET 配置不能带查询参数 |
| 409 | `immutable_vendor`、`immutable_model` | 改用新渠道或新别名，或通过部署变更原映射。先下架也不能解锁 |
| 409 | `separate_key_update_required`、`separate_price_update_required` | 把启停与换 Key 或调价分开，每步重读版本 |
| 409 | `price_removal_confirmation_required` | 核对 `removed_fields`。保留规则时补回缺失字段，确需删除时按[调价步骤](#调价下架或恢复模型)显式确认 |
| 412 | `version_mismatch` | 缺少、重复、格式错误或过期的 If-Match。重新 GET，比较最新记录，重新生成请求体并预检 |
| 422 | `invalid_api_key_format`、`route_not_admitted` | 检查 Key 格式或准入条件，核对链、最终确认状态及授权快照 |
| 503 | `shell_unavailable`、`registry_unavailable` | 本次更新未获准，检查 Shell 或 RPC、区块高度和合约配置，恢复后重读再试 |
| 503 | `catalog_update_failed`、`key_update_unconfirmed`、`price_unconfirmed` | 外部写入可能部分成功，按下表处理 |

**遇到超时、断连或以下三类错误，不能假设变更已回滚。** 内部调用的 `ControlTimeoutSeconds` 默认 150 秒，已鉴权的管理请求默认写超时 360 秒，代理可能更早超时。管理操作串行，后续 GET 也可能等待上一笔写入完成。

| 情况 | 当前状态 | 恢复步骤 |
| --- | --- | --- |
| `catalog_update_failed` | Shell 没发布新别名，版本未推进，New API 可能已有部分记录 | 先 GET，再用**同一别名和完整目标配置**重试。未解决前不要向同一渠道追加其他模型。重复失败时查 Configure 日志 |
| `key_update_unconfirmed` | Egress 可能已换 Key。正式写会更新 ETag，GET 看不到实际 Key | 重读版本，用相同目标 Key 和原配置重试，确认后做一次小请求。需要回退时重新提交保管好的旧 Key |
| `price_unconfirmed` | 不自动回滚或暂停推理。New API 写入可能部分或全部生效，版本已推进 | 重读配置，对照已上架报价，保持启停状态不变，重新 PUT 完整模型和期望价格。确认待处理标记消失，再核对 Router |
| 客户端超时或断连 | 调用方不知道写入是否完成 | 等管理接口恢复，GET 比较版本和目标记录。若已生效则继续验证，未确认则按上面对应步骤处理 |

例如调价失败时，响应还带新的 ETag。

```json
{"error":"price_unconfirmed","version":"25dc22dc-9238-48e0-9ee8-cbfadf37d179"}
```

此时 `models[alias].pricing` 保留原配置价，`unconfirmed_prices[alias]` 记录本次目标价。若启动时仅公开报价回读失败，服务仍可启动，`unverified_baseline[alias]` 为 true，原配置价也没有得到确认。**此时没有可回退的已确认价格。** Shell 只发布完整匹配基准价、待确认目标价或最近一次已观察到的目标价的 New API 报价。没有匹配或计费模式异常时，`/api/pricing` 跳过该模型，其他正常模型仍可同步。可按别名重新 PUT 相同目标价进行确认。不要用一次 GET 的旧值推断实际扣费。

启动时 Configure 最多读取 3 次公开报价，重试间隔依次为 250 和 500 毫秒，单次超时 4 秒。只重试读取。静态部署仍要求所有受管价格通过校验。在线管理模式只标记未通过的模型。后续读取 `/api/pricing` 时，若该别名可见且报价完整匹配，Shell 自动清除启动标记，配置版本保持不变。跨版本的旧响应不能触发确认。管理操作占用写锁时等下次读取。调价失败留下的目标仍须人工 PUT 确认。

排查时先按别名查 Configure 的 `TeeTLS startup pricing` 和 Shell 的 `TeeTLS quote`。Shell 只记录状态变化。`configured_fallback` 表示回退配置价，`pending_match` 和 `previous_match` 分别表示当前或上一次观察到的待确认报价，`skipped_*` 表示跳过模型，恢复匹配时记录 `matched`。

## 持久化与回退

- 厂商、地址和 Key 由部署侧更新 `TEETLS_UPSTREAMS` 和对应凭证来源。管理接口不会修改 Secret Manager 或链上合约。启动时被环境策略禁用的渠道不会出现在管理基准中，GET 不存在的渠道按新增处理。
- 模型映射、能力和价格更新到对应环境的 `line.json` 与 `pricing.json`，按[受管部署流程](deploy/managed/README.md)发布。不要把 Key 写进配置文件或镜像。
- 普通回退使用最新 ETag 提交变更前的价格、启停状态或保管好的旧 Key。误加的模型或渠道先停用。**不要把重启当成单条回滚**，它会重置该实例的全部临时变更。Egress 单独重启丢失凭证会话时，Shell 检测到后也会退出重启。New API 数据库不能用于恢复这些临时变更。
- 多实例逐台核对。记录目标实例、操作者、变更时间、变更项、前后版本与验证结果，避免保存完整请求和凭证。

## 排空操作

排空针对整个实例，和模型管理独立。使用目标实例独立地址，不传请求体、查询参数或 If-Match。查询可用 READ 或 DRAIN。修改需部署时启用 `--enable-drain` 并配置独立的 DRAIN 令牌及状态目录。

```bash
read -rs -p 'TeeTLS DRAIN token: ' DRAIN_TOKEN; printf '\n'
shell_api DRAIN_TOKEN /internal/drain-status
# 确认新流量已切走后，才对旧实例执行
shell_api DRAIN_TOKEN /internal/drain -X PUT
# 仅回滚时执行，恢复后再切回流量
# shell_api DRAIN_TOKEN /internal/drain -X DELETE
```

三种请求成功均返回 200 和当前状态。示例为已停止接收新推理、仍有一条流式请求。

```json
{
  "enabled": true, "draining": true, "drained": false,
  "active_requests": 1, "active_streams": 1, "active_reads": 0,
  "pending_proofs": 0, "expired_unfetched_proofs": 0,
  "last_inference_at": "2026-01-01T00:00:10Z",
  "rejected_requests": 0, "last_rejected_at": null,
  "started_at": "2026-01-01T00:00:00Z"
}
```

- `enabled` 表示能否控制排空。`draining` 为 true 时，新推理返回 503 和 `teetls_draining`，在途请求继续。观察 `rejected_requests` 是否仍在增长。
- `drained` 要求正在排空、活动推理和受保护的读取均为零、没有待领取的密封证明。流式请求已包含在 `active_requests` 中。还要独立确认 Gateway 验签和 Router 对账已完成，详见[停机检查](deploy/managed/README.md#蓝绿发布和排空)。
- 排空接口错误通常为空响应体。400 检查参数或请求体，401 检查权限，405 检查方法，503 检查排空状态目录。排空标记随卷保留，计数随进程重置。

完成后清理当前终端的变量并关闭会话。

```bash
unset ADMIN_TOKEN LINE_TOKEN DRAIN_TOKEN CFG ETAG VENDOR MODEL TARGET
```
