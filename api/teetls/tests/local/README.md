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
