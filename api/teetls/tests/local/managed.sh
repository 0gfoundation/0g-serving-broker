#!/bin/sh
set -eu
umask 077
printf '{"alpha":"internal","beta":"internal"}' >/tmp/lines.json
cp /tokens/NEWAPI_LINE_TOKEN /tmp/line-token
export TEETLS_TEST_ADMIN="$(cat /tokens/NEWAPI_READ_TOKEN)"
exec /bin-test/line.test -test.run '^TestLineNewAPI$' -test.v -test.timeout 150s
