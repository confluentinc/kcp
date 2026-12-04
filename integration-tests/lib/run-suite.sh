#!/usr/bin/env bash
# run-suite.sh SUITE PREFIX [SELECTOR] — compiles the e2e suite in
# integration-tests/SUITE (and the linux kcp binary the tests run as a
# subprocess) for the cluster node's architecture, ships them plus the rendered
# credential files into the suite's runner pod, and executes the test binary
# there. Each suite's run.sh calls it; SUITE/state.sh says where its
# environment lives and setup.sh's .env carries its PREFIX_* settings.
#
# The runner pod is deployed by setup.sh, not here. The suite cannot run on the
# developer's machine: reconcile reads the live gateway CR with in-cluster
# config, kcp verifies a hot reload on each gateway pod, and the clients reach
# the gateway by its in-cluster SNI names.
#
# Security: the destination SASL password is delivered to the pod ONLY via the
# tbm-rest-credentials Secret -> pod-spec env (see the runner template). It is
# NEVER put on a kubectl exec argv: only the non-secret PREFIX_* vars of .env
# are passed.
#
# SELECTOR becomes -test.run; export GOTEST_FLAGS for anything else. With
# E2E_KILL_STALE_CLIENTS=1, Kafka CLI clients an interrupted earlier run left in
# the pod are killed first.
#
# Every run is saved to SUITE/.reports/<date>-<time>/ (gitignored): run.log is
# the whole run, and each test gets its own folder holding what the test saved
# (manifests, kcp's raw output per run, client logs) and test.log, its slice of
# run.log.
set -euo pipefail

SUITE="$1"
PREFIX="$2"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../${SUITE}" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=/dev/null
. "${SCRIPT_DIR}/state.sh"

[ -f "${ENV_FILE}" ] || { echo "FATAL: ${ENV_FILE} not found - run setup.sh first" >&2; exit 1; }
# shellcheck disable=SC1090
set -a; . "${ENV_FILE}"; set +a

var() { local name="${PREFIX}_$1"; printf '%s' "${!name}"; }
PROFILE="$(var KUBE_CONTEXT)"
NAMESPACE="$(var NAMESPACE)"
RUNNER="$(var RUNNER_POD)"

RUN_SELECTOR=""
[ -n "${3:-}" ] && RUN_SELECTOR="-test.run ${3}"
GOTEST_FLAGS="${GOTEST_FLAGS:-}"

RUN_ID="$(date +%Y-%m-%d-%H%M%S)"
RUN_DIR="${SCRIPT_DIR}/.reports/${RUN_ID}"
POD_RUN_DIR="/workspace/reports/${RUN_ID}"
mkdir -p "${RUN_DIR}"

k() { kubectl --context "${PROFILE}" -n "${NAMESPACE}" "$@"; }

# put_file SRC DEST — copy a local file into the runner pod without tar (the
# cp-server image has none, so `kubectl cp` cannot be used).
put_file() {
  k exec -i "${RUNNER}" -- sh -c "cat > '$2'" < "$1"
}

main() {
  # main runs inside the tee pipeline below, where the caller's errexit is off;
  # turn it back on so a failed step still stops the run.
  set -euo pipefail
  BUILD_DIR="$(mktemp -d)"
  TEST_BIN="${BUILD_DIR}/${SUITE}-e2e.test"
  KCP_BIN="${BUILD_DIR}/kcp-linux"
  trap 'rm -rf "${BUILD_DIR}"' EXIT

  # Match the node, not the host: the binaries run in a pod. GOTOOLCHAIN=auto lets
  # go fetch the toolchain pinned in .go-version when the local goenv lacks it.
  NODE_ARCH="$(kubectl --context "${PROFILE}" get nodes -o jsonpath='{.items[0].status.nodeInfo.architecture}')"
  echo "Node architecture: ${NODE_ARCH}"

  echo "Compiling the ${SUITE} e2e suite for linux/${NODE_ARCH}..."
  (
    cd "${REPO_ROOT}"
    GOTOOLCHAIN=auto CGO_ENABLED=0 GOOS=linux GOARCH="${NODE_ARCH}" \
      go test -c -tags e2e -o "${TEST_BIN}" "./integration-tests/${SUITE}/"
  )

  echo "Building the linux kcp binary (execute subprocess) ..."
  (
    cd "${REPO_ROOT}"
    GOTOOLCHAIN=auto CGO_ENABLED=0 GOOS=linux GOARCH="${NODE_ARCH}" \
      go build -ldflags "-X github.com/confluentinc/kcp/internal/build_info.Version=0.0.0-localdev -X github.com/confluentinc/kcp/internal/build_info.Commit=unknown -X github.com/confluentinc/kcp/internal/build_info.Date=unknown" \
      -o "${KCP_BIN}" .
  )

  echo "Waiting for the runner pod ${RUNNER} to be Ready..."
  k wait --for=condition=Ready pod/"${RUNNER}" --timeout=120s

  echo "Copying binaries and rendered files into the runner..."
  put_file "${TEST_BIN}" "/workspace/${SUITE}-e2e.test"
  k exec "${RUNNER}" -- chmod +x "/workspace/${SUITE}-e2e.test"
  put_file "${KCP_BIN}" /workspace/kcp
  k exec "${RUNNER}" -- chmod +x /workspace/kcp

  k exec "${RUNNER}" -- mkdir -p /workspace/rendered
  for f in "${RENDERED_DIR}"/*; do
    [ -f "${f}" ] || continue
    put_file "${f}" "/workspace/rendered/$(basename "${f}")"
  done
  k exec "${RUNNER}" -- sh -c 'chmod 600 /workspace/rendered/*'

  if [ "${E2E_KILL_STALE_CLIENTS:-}" = 1 ]; then
    # Clients left running are still members of their groups, which the next
    # reset could not delete. pkill exits 1 when nothing matches. It is exec'd
    # without a shell, so the pattern matches no command line but the clients'.
    echo "Stopping Kafka clients left in the runner by an earlier run..."
    k exec "${RUNNER}" -- pkill -KILL -f 'org[.]apache[.]kafka[.]tools[.](consumer[.]ConsoleConsumer|VerifiableProducer|VerifiableConsumer)' ||
      echo "  none running"
  fi

  echo ""
  k exec "${RUNNER}" -- mkdir -p "${POD_RUN_DIR}"

  echo "=== Running the ${SUITE} suite in-cluster ==="
  # Every PREFIX_* setting of .env but the two the pod has no use for; the
  # rendered dir is rewritten to the in-pod path.
  local settings=()
  while IFS='=' read -r key _; do
    case "${key}" in
      "${PREFIX}_KUBE_CONTEXT" | "${PREFIX}_RUNNER_POD" | "${PREFIX}_RENDERED_DIR") ;;
      "${PREFIX}"_*) settings+=("${key}=${!key}") ;;
    esac
  done < "${ENV_FILE}"
  # shellcheck disable=SC2086
  k exec "${RUNNER}" -- env \
    "${PREFIX}_RENDERED_DIR=/workspace/rendered" \
    "${PREFIX}_REPORTS_DIR=${POD_RUN_DIR}" \
    "${settings[@]}" \
    "/workspace/${SUITE}-e2e.test" -test.v -test.timeout 90m ${RUN_SELECTOR} ${GOTEST_FLAGS}
}

# Output goes to the terminal and run.log; the exit code is main's.
set +e
main 2>&1 | tee "${RUN_DIR}/run.log"
status=${PIPESTATUS[0]}
set -e

# Whatever the result, copy the tests' report folders out of the runner pod,
# then give each folder its test's slice of run.log (from its `=== RUN` line to
# its `--- PASS/FAIL/SKIP` line).
if k exec "${RUNNER}" -- test -d "${POD_RUN_DIR}" 2>/dev/null; then
  # No tar in the image: stream a tar built by the pod's python3 and unpack it here.
  k exec "${RUNNER}" -- python3 -c "import sys,tarfile; t=tarfile.open(fileobj=sys.stdout.buffer, mode='w|'); t.add('${POD_RUN_DIR}', arcname='.'); t.close()" |
    tar -x -C "${RUN_DIR}" ||
    echo "WARN: could not copy the per-test reports out of ${RUNNER}" >&2
fi
for dir in "${RUN_DIR}"/*/; do
  [ -d "${dir}" ] || continue
  name="$(basename "${dir}")"
  awk -v start="=== RUN   ${name}" -v end="^--- (PASS|FAIL|SKIP): ${name} " \
    '$0 == start { on = 1 } on { print } on && $0 ~ end { exit }' "${RUN_DIR}/run.log" > "${dir}test.log"
done
echo "Reports saved: ${RUN_DIR}"
exit "${status}"
