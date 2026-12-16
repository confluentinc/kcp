#!/usr/bin/env bash
# Builds the route-conversion suite and runs it in the rc-runner pod
# (../lib/run-suite.sh). Arg: an optional -test.run selector.
set -euo pipefail
exec bash "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../lib/run-suite.sh" route-conversion KCP_RC "$@"
