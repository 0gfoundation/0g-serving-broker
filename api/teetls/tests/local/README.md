# 本地 TeeTLS 联测

从 `0g-serving-broker/api/teetls` 执行。需要 Go 1.25、Python 3、Node.js、Docker Compose v2，三个仓库在同一父目录。以下示例使用独立、空白的 Docker 项目和全新的临时目录。Hardhat 使用公开测试账户，仅供隔离网络。不要复用生产配置或已有的 New API。所有运行时网络均为 internal，无宿主机映射端口。下文的 docker-compose 在 Docker Desktop 可换成 docker compose。

## 编译与部署

```sh
set -eu
umask 077
work=$(mktemp -d /private/tmp/teetls-test.XXXXXXXX)  # Linux 可用 /tmp
mkdir "$work/bin" "$work/contract"
arch=$(go env GOARCH)  # 若 Docker 运行另一架构，请用 Docker 的 GOARCH
export TMPDIR=/tmp
go test -mod=readonly -count=1 -race -cover . ./internal/evidence ./cmd/configure ./tests/local
go test -mod=readonly -count=1 -race ../common/tee ../inference/config ../inference/internal/ctrl ../inference/internal/proxy ../inference/internal/handler
go test -mod=readonly -count=1 -tags integration -timeout 12m ../inference/integration_test
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$work/bin/" ./cmd/...
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go test -c -o "$work/bin/lab.test" .
python3 deploy/plugins.py ../../../0g-router/supply-lines/newapi/plugins "$work/bin/plugins"
node tests/local/seedance.mjs "$work/bin/plugins/byteplus-seedance.js"
python3 tests/local/env.py "$work/bin" > "$work/p1.env"
src="$PWD/tests/local/router_test.go.txt"
(
 cd ../../../0g-router/backend
 python3 -c 'import json,sys,os;print(json.dumps({"Replace":{os.path.abspath("pkg/contract/teetls_local_test.go"):sys.argv[1]}}))' "$src" > "$work/overlay.json"
 CGO_ENABLED=0 GOOS=linux GOARCH=$arch go test -c -overlay="$work/overlay.json" -o "$work/bin/router.test" ./pkg/contract
 go test -count=1 ./pkg/supplyline ./pkg/inference -run 'E2EE|TeeTLS|RoutingProof|VerifyTEE|Video|Speech|Image|Dispatch_|Verifier|ConsumeLog|Fallback'
)
(
 cd ../../../0g-serving-contract
 cp -R contracts src test scripts tsconfig.json hardhat.config.ts yarn.lock package.json "$work/contract/"
)
docker run --rm -v "$work/contract:/app" -w /app node:20-bookworm-slim sh -ec 'yarn install --frozen-lockfile --ignore-scripts --network-concurrency 6 && ./node_modules/.bin/hardhat compile && ./node_modules/.bin/hardhat test'
labcompose() { docker-compose --env-file "$work/p1.env" -f tests/local/compose.yaml "$@"; }
labcompose up -d
sleep 6
labcompose exec -T chain sh /suite/deploy.sh
labcompose exec -T runner python /suite/setup.py
labcompose exec -T -e TEETLS_P1=1 runner /bin-test/lab.test -test.run '^TestNewAPI' -test.v
labcompose exec -T -e TEETLS_P1=1 runner python -c 'import os;from _newapi import root_session;os.environ["TEETLS_TEST_ADMIN"]=root_session();os.execl("/bin-test/lab.test","lab.test","-test.run","^TestNewAPIReconcile$","-test.v")'
```

Colima 需要挂载工作区和临时目录。Testcontainers 可单独指定 DOCKER_HOST 和 TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE。启动前确认 Compose 项目 teetls-p1 未占用。仅在新链执行 deploy.sh，核对 LedgerManager 和 InferenceServing 地址与 router_test.go.txt、config.yaml 一致。重新启动 Hardhat 节点会丢失链状态，旧 deployments 不能当作新链部署结果。

## 真实进程、账单与验签

```sh
labcompose exec -T runner python /suite/stack.py
sleep 10
labcompose exec -T chain node /suite/fund.cjs
labcompose exec -T -e TEETLS_P1=1 runner /bin-test/lab.test -test.run '^TestLocal(Broker|Sealed|Rejected|StreamEvidenceFailure|StreamPublished)$' -test.v
labcompose exec -T mysql sh -c 'MYSQL_PWD=$MYSQL_PASSWORD mysql -uprovider provider -e "SELECT upstream,input_count,output_count,fee FROM request"'
sleep 85
labcompose exec -T chain node /suite/fund.cjs --check
```

从 5 × 10¹⁸ 开始，聊天共扣 94,000,000,000，含一次密封请求及一次成功的 SSE 请求。证据失败的 SSE 请求不会额外扣款。拒绝请求可能留下零费用占位行。Event 每分钟强制结算一次，完成后会清理已结算请求。切换视频前确认余额已同步。下列命令只停止专用 runner 内的两个测试进程。切换服务会重新注册，需要在链上重新确认签名者。

```sh
labcompose exec -T runner sh -c 'killall -TERM shell 0g-inference-event'
sleep 3
labcompose exec -T -e VIDEO=1 runner python /suite/stack.py
sleep 10
labcompose exec -T chain node /suite/fund.cjs --ack
labcompose exec -T -e TEETLS_P1_VIDEO=1 runner /bin-test/lab.test -test.run '^TestLocalVideo$' -test.v
keys=$(labcompose exec -T mysql sh -c 'MYSQL_PWD=$MYSQL_PASSWORD mysql -N -uprovider provider -e "SELECT chat_key FROM video_poll_job ORDER BY id"')
labcompose exec -T -e LOCAL_KEYS="$keys" runner /bin-test/router.test -test.run '^TestLocalProof$' -test.v
sleep 85
labcompose exec -T chain node /suite/fund.cjs --check
# 可选，在视频结算完成后切换到媒体计费测试。暂停 Event 以保留账单。
labcompose exec -T runner killall -TERM 0g-inference-event
for kind in speech edit; do
  labcompose exec -T runner killall -TERM shell
  sleep 3
  labcompose exec -T -e MEDIA_BILLING="$kind" runner python /suite/stack.py
  sleep 10
  labcompose exec -T chain node /suite/fund.cjs --ack
  labcompose exec -T -e MEDIA_BILLING="$kind" -e TEETLS_P1=1 runner /bin-test/lab.test -test.run '^TestLocalMediaBilling$' -test.v
  labcompose exec -T mysql sh -c 'MYSQL_PWD=$MYSQL_PASSWORD mysql -uprovider provider -e "SELECT model_name,unit,input_count,output_count,fee FROM request WHERE fee>0"'
done
# speech 预期 13 秒、18 输入 token，edit 预期 1 张。每次切换前记录结果。
labcompose stop
```

每轮视频两笔共扣 45,000,000,000。此处只运行一次重建 Egress 的版本，报告的实测有两轮。视频测试在创建与查询之间销毁 HTTP 服务、Unix socket 和内存表，用相同目录重建，模拟厂商换新证书。Router 测试通过 Go overlay 加载，先验证默认客户端拒绝内网地址，再用从本机 Shell 捕获的证明在内存回放。不会修改 Router 或访问外部服务。管理令牌、临时钱包和原始日志不要上传。

## Dev CVM 上模拟 Gateway 检查

仅用于隔离的 Dev CVM。复用网关协议库和本地 Hardhat 会话，在独立客户端验证 DCAP、启动策略、Quote 签名、密钥绑定和链上 ACK。额外要求密封响应的 routing_proof 与主签名绑定相同的一对摘要，并匹配预期中转站和证书。这个附加要求只由测试客户端执行，不能据此推断线上 Gateway 已执行相同检查。

在 api/teetls 目录用独立 modfile 和 overlay 构建，以免将 DCAP 依赖引入 Broker。work 指向独立临时目录。

```sh
work=$(mktemp -d)
cp ../go.mod "$work/gateway.mod"
cp ../go.sum "$work/gateway.sum"
go mod edit -modfile="$work/gateway.mod" -require=github.com/google/go-tdx-guest@v0.3.1
python3 -c 'import json,os; print(json.dumps({"Replace":{os.path.abspath("gateway_dev_test.go"):os.path.abspath("tests/local/gateway_test.go.txt")}}))' > "$work/gateway.json"
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -mod=mod -modfile="$work/gateway.mod" -overlay="$work/gateway.json" -c -o "$work/gateway.test" .
```

在能解析 shell:3080 和 chain:8545 的临时容器执行。需能获取 Intel 验证材料和吊销列表。测试合约地址、账户和部署顺序与本目录的 deploy.sh、fund.cjs 一致，链 ID 限定 31337。不要公开 Hardhat 端口。

- 预先核对并固定 DEV_MRTD、DEV_RTMR1、DEV_RTMR2（各 48 字节）、DEV_COMPOSE（32 字节），使用小写十六进制且不带 0x。不要在验证时从待验响应生成允许列表。Dev 机器首次采集的基线只能用于检测后续变化，不能证明手动启动的容器被启动度量覆盖。
- DEV_GATEWAY=1 ./gateway.test -test.run '^TestDevGateway$' -test.v 只检查身份。反例使用本地策略和链上记录副本，不修改链上状态。
- 确认已配置 relay0g、qwen-flash 和费用上限后，另设 DEV_CHAT=1 及 DEV_LEAF（独立核对的上游叶证书 SHA-256）。该模式会发送非流式和流式各一次，每次最多 16 个输出 token。两次请求共用本次运行已验证的 Quote。证书轮换后需重新核对。测试不覆盖生产代理选路、缓存刷新或运行时制品准入。

### Dev 密封异步图片

使用上面同一份测试二进制和独立的测试链，切换到 text-to-image 服务并完成测试链 ACK 后再执行。测试配置需要支持 relay0g 下的 minimax-image-01、b64_json 和异步任务。保留前面核对过的度量与证书变量。仅下面显式开启的测试会调用一次单张图片生成。

```sh
DEV_GATEWAY=1 DEV_ASYNC_IMAGE=1 ./gateway.test -test.run '^TestDevAsyncImage$' -test.v -test.timeout 145s
```

检查提交时 prompt 已加密、处理中没有提前发布签名、错误任务 ID 与其他用户密钥不能解密、正确结果只计一张、两份签名绑定同一请求、重复轮询的响应与签名句柄一致。另查 New API 请求数、Broker 账单和测试链余额，确认读取没有再次触发计费。

### Dev 异步图片编辑验签

在 image-editing 服务下以 multipart 提交 `POST /v1/async/images/edits`。保存包含 boundary 的请求体原始字节，使用返回的 jobId 轮询 `GET /v1/async/jobs/{jobId}`。另一用户访问应被拒绝。完成后使用 ZG-Res-Key 读取签名，验证签名者、厂商、叶证书指纹和请求摘要。响应摘要取轮询结果中 `data` 对应的原始 JSON 字节（Go 可用 `json.RawMessage`）。解析后重新序列化会改变转义或数字表示，导致摘要不匹配。重复读取应返回相同结果和签名句柄，且无新增上游调用和扣费。

### 视频联测边界

`TestLocalVideo` 模拟 MiniMax 与百炼厂商接口。将 Router 当作视频厂商时，`GET /v1/videos/{id}` 终态可以只含任务信息，下载需要对同源 `/v1/videos/{id}/content` 再次鉴权。直接测试这个接口只能验证上游协议。完整链路需使用 `VideoFormat=openai` 及带授权的同源下载配置。通过 Broker 提交后，分别在处理中和终态确认后重启 Egress。检查另一账户读取和下载均被拒绝、原账户能重复下载 MP4、终态签名绑定原始请求和轮询结果、实际秒数与唯一一笔扣款一致。签名不覆盖 MP4 字节。
