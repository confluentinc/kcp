#!/usr/bin/env bash
# Deletes the reversible-static E2E cluster (Minikube profile
# kcp-e2e-reversible-static, see state.sh) and its generated files. The other
# e2e environments are left alone.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=state.sh
. "${SCRIPT_DIR}/state.sh"

echo "Tearing down reversible-static E2E profile '${PROFILE}'..."
minikube delete --profile "${PROFILE}" || true

rm -rf "${STATE_DIR}"
echo "Done."
