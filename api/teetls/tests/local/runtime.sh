#!/bin/sh
# Only disposable volumes and internal networks. Never use a deployed relay.
set -eu
cd "$(dirname "$0")/../.."
umask 077
work=$(mktemp -d "$PWD/../../../.teetls-runtime.XXXXXXXX")
project="teetls-runtime-$$"
compose() {
    if command -v docker-compose >/dev/null; then
        docker-compose -p "$project" -f "$work/lab.yaml" "$@"
    else
        docker compose -p "$project" -f "$work/lab.yaml" "$@"
    fi
}
cleanup() {
    if [ -s "$work/lab.yaml" ]; then compose down -v; fi
    rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' INT TERM
python3 tests/local/managed.py "$work" --runtime
mkdir "$work/bin"
arch=$(docker version --format '{{.Server.Arch}}')
(
    export CGO_ENABLED=0 GOOS=linux GOARCH="$arch"
    go build -mod=readonly -o "$work/bin/" ./cmd/bootstrap ./cmd/configure
    go test -mod=readonly -c -o "$work/bin/line.test" .
)
compose up -d
for n in $(seq 1 60); do
    if compose exec -T runner test -S /tokens/configure.sock; then break; fi
    sleep 1
done
compose exec -T -e GODEBUG=x509usefallbackroots=1 runner /bin-test/line.test \
    -test.run '^TestRuntimeNewAPI$' -test.v -test.timeout 240s

# Stopping the long-lived manager should release its root login even when
# the dedicated New API database survives the process.
active_sessions() {
    compose exec -T newapi-db psql -U newapi -d newapi -Atc \
        "SELECT count(*) FROM user_sessions WHERE status = 'active' AND user_id = (SELECT id FROM users WHERE username = 'root')"
}
test "$(active_sessions)" = 1
compose stop configure
test "$(active_sessions)" = 0
echo "Configure released its New API session"
