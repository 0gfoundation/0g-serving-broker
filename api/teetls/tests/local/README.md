# 单 Base URL 联测

在 api/teetls 执行。需要 Go 1.25、Docker Compose v2、Python 3、Node.js 和相邻的 0g-router 源码。只读取 Router 的插件源文件和初始化助手。使用全新项目，所有网络均为 internal，无宿主机映射。先检查没有同名的旧栈。测试钱包、链、RPC、真实厂商密钥和 dstack 均不需要。

```sh
set -eu
umask 077
work=$(mktemp -d)
mkdir "$work/bin"
arch=$(docker run --network none --rm python:3.12-alpine uname -m)
case "$arch" in aarch64|arm64) arch=arm64 ;; x86_64) arch=amd64 ;; *) exit 1 ;; esac
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -mod=readonly -o "$work/bin/configure" ./cmd/configure
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go test -mod=readonly -c -o "$work/bin/line.test" .
python3 deploy/plugins.py ../../../0g-router/supply-lines/newapi/plugins "$work/bin/plugins" --openai-video-model studio-video
node tests/local/openai-video.mjs "$work/bin/plugins/openai-video.js"
python3 - "$work/bin" > "$work/lab.env" <<'PY'
import secrets, sys
for k in ("DB_PASSWORD","ROOT_PASSWORD","SESSION_SECRET","CRYPTO_SECRET"):
    print(k+"=Test"+secrets.token_hex(16))
print("LINE_BIN="+sys.argv[1])
PY
linelab() { docker compose --env-file "$work/lab.env" -f tests/local/compose.yaml "$@"; }
test -z "$(linelab ps -aq)"
linelab up -d
linelab exec -T runner python /suite/run.py
linelab exec -T -e TEETLS_P1=1 runner /bin-test/line.test -test.v -test.run '^TestNewAPI(Media|Videos)?$' -test.timeout 300s
linelab down -v
```

以下两组含视频的测试仅通过测试二进制启用原有任务实现。第一组通过原版 New API、PostgreSQL 和模拟 HTTPS 厂商验证别名选路、目录与价格、请求日志、密封和普通聊天、媒体、视频任务、终态证据以及重新构建 Shell 后下载。第二组覆盖已有转发器的并发、错误处理、协议转换与六条视频驱动。测试依赖不同，不能用普通 go test 替代。开发版镜像可能缓存价格表，run.py 等待目标别名可见。若测试中断，用相同的临时环境文件清理本轮项目。

这些测试在进程内使用 mock TEE 和模拟厂商，真实运行的依赖只有 New API 与 PostgreSQL。没有验证 CVM 度量白名单、正式 Gateway、真实上游账单或 Router 用户扣款。

## 非链服务自动初始化

先按上面的命令准备 work/bin 下的 Linux 程序。需要 PyYAML。使用 Docker 可以挂载的临时工作目录。脚本从受管 Compose 派生隔离栈，只运行 bootstrap、PostgreSQL、New API、configure 和模拟厂商的测试进程。使用单独项目名和新卷。

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -mod=readonly -o "$work/bin/" ./cmd/...
cp tests/local/managed.sh "$work/bin/"
python3 tests/local/managed.py "$work"
project=teetls-managed-$(date +%s)
managedlab() { docker compose -p "$project" -f "$work/lab.yaml" "$@"; }
managedlab up -d
managedlab wait configure
managedlab restart new-api newapi-db
managedlab run --rm --no-deps bootstrap
managedlab run --rm --no-deps configure
managedlab exec -T runner sh /bin-test/managed.sh
managedlab down -v
```

这里使用自动初始化生成的推理和 log:read 令牌。两家模拟厂商检查收到的认证值，New API 渠道中仅有占位串。验证普通与流式聊天、密封请求、别名、账单、图片、语音、向量，以及目录不发布视频和异步图片、直接提交任务返回 404。不访问云端，不验证 dstack 的密钥注入和真实 CVM 重启。
