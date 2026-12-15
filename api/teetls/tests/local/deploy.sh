#!/bin/sh
set -eu
export HARDHAT_NETWORK=localhost
./node_modules/.bin/hardhat deploy --no-compile --tags ledger
SERVICE_TYPE=inference SERVICE_VERSION=v1.0 SET_RECOMMENDED=true ./node_modules/.bin/hardhat deploy --no-compile --tags deploy-service
