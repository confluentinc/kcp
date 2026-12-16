# Sourced by setup.sh, run.sh and teardown.sh: where the static-to-dynamic
# environment for one gateway mode lives. Each mode (GATEWAY_MODE=hot-reload
# or rollout, default hot-reload) has its own Minikube profile (also its
# kubectl context) and its own folder of generated files, so both can be up,
# and run tests, at the same time, alongside the other e2e environments.
#
# hot-reload is a gateway with spec.hotReload.enabled true, rollout one with it
# false. The conversion always rolls the gateway pods in both (the route starts
# binding the destination, so CFK mounts its swap-auth secret); the two modes
# prove kcp confirms the change through the roll path either way.
#
# The caller sets SCRIPT_DIR.

GATEWAY_MODE="${GATEWAY_MODE:-hot-reload}"
case "${GATEWAY_MODE}" in
  hot-reload) HOT_RELOAD_ENABLED="true" ;;
  rollout) HOT_RELOAD_ENABLED="false" ;;
  *)
    echo "FATAL: GATEWAY_MODE must be 'hot-reload' or 'rollout', got '${GATEWAY_MODE}'" >&2
    exit 1
    ;;
esac

PROFILE="kcp-e2e-s2d-${GATEWAY_MODE}"

# setup.sh's generated files for this mode: .env (the settings run.sh reads) and
# rendered/ (the gateway CR and credential files run.sh copies into the runner pod).
STATE_DIR="${SCRIPT_DIR}/.state/${GATEWAY_MODE}"
ENV_FILE="${STATE_DIR}/.env"
RENDERED_DIR="${STATE_DIR}/rendered"
