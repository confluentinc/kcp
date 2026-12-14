#!/usr/bin/env bash
# Builds the reversible-static suite and runs it in the rs-runner pod
# (../lib/run-suite.sh). Arg: an optional -test.run selector. A run cut short
# leaves its Kafka clients in the pod, still members of their groups, so they
# are killed first.
set -euo pipefail
E2E_KILL_STALE_CLIENTS=1 exec bash "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../lib/run-suite.sh" reversible-static KCP_RS "$@"
