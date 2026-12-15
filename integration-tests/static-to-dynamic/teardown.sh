#!/usr/bin/env bash
# Deletes one gateway mode's static-to-dynamic E2E cluster (Minikube profile
# kcp-e2e-s2d-<mode>, see state.sh; GATEWAY_MODE=hot-reload default, or
# rollout) and its generated files. Every other e2e environment is left alone.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=state.sh
. "${SCRIPT_DIR}/state.sh"

echo "Tearing down static-to-dynamic E2E profile '${PROFILE}'..."
minikube delete --profile "${PROFILE}" || true

rm -rf "${STATE_DIR}"
echo "Done."
