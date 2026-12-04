# Shared setup steps for the live Confluent Platform + Confluent Gateway e2e
# suites (integration-tests/idempotent-fsm, integration-tests/route-conversion, and
# the tracing suite's copies of them under integration-tests/tracing).
# Sourced by each suite's setup.sh, never run on its own. Each function is one
# step of the original idempotent-fsm setup.sh, moved here unchanged so the two
# environments cannot drift: the version pins, minikube, images, the CFK
# operator, the CP credentials and CA, the KRaft controllers and Kafka brokers,
# the gateway licence and client-tls keystore, the destination REST credential
# secret, the KafkaRestClass, and the static route's swap-auth secrets. The
# e2e_deploy_gateway and later steps are what route-conversion and
# reversible-static share beyond that.
#
# The caller sets PROFILE, NAMESPACE and RENDERED_DIR before calling any step,
# and GATEWAY_NAME before e2e_create_client_tls. The cluster manifests these
# steps apply live in integration-tests/idempotent-fsm/testdata/manifests and
# are shared, not copied (E2E_MANIFESTS_DIR).

E2E_LIB_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
E2E_MANIFESTS_DIR="$(cd "${E2E_LIB_DIR}/../idempotent-fsm/testdata/manifests" && pwd)"

# --- Version pins (spine from integration-tests/migration) ---
AWS_REGION="${AWS_REGION:-us-east-1}"
# CFK 3.4.0 is public: the chart comes from Confluent's Helm repo and its default
# operator image (confluentinc/confluent-operator:0.2038.1) is multi-arch.
CFK_CHART_REPO="${CFK_CHART_REPO:-https://packages.confluent.io/helm}"
CFK_CHART_VERSION="${CFK_CHART_VERSION:-0.2038.1}"
# The public gateway and init-container images are multi-arch, so the pods run
# natively on both a local (arm64) and a CI (amd64) node.
GATEWAY_TAG="${GATEWAY_TAG:-1.4.0}"
GATEWAY_IMAGE="${GATEWAY_IMAGE:-confluentinc/confluent-gateway-for-cloud:${GATEWAY_TAG}}"
INIT_IMAGE="${INIT_IMAGE:-confluentinc/confluent-init-container:3.4.0}"
CP_SERVER_TAG="${CP_SERVER_TAG:-8.1.2}"
WAIT_TIMEOUT="${WAIT_TIMEOUT:-900s}"

# Well-known throwaway test credential for the destination SASL/REST leg. Matches
# destination-credentials.yaml (testuser/testpassword). Delivered to a runner pod
# via the tbm-rest-credentials Secret (pod-spec env), never on a kubectl exec argv.
DEST_SASL_USER="${DEST_SASL_USER:-testuser}"
DEST_SASL_PASSWORD="${DEST_SASL_PASSWORD:-testpassword}"

# --- Licence knobs (from integration-tests/migration-hot-reload) ---
LICENSE_SECRET_ID="${LICENSE_SECRET_ID:-kcp/e2e/gateway-license}"
GATEWAY_LICENSE_GCP_SECRET="${GATEWAY_LICENSE_GCP_SECRET:-}"

# Two CP clusters + gateway JVMs + operator need more headroom than migration's
# single-purpose profiles.
MINIKUBE_CPUS="${MINIKUBE_CPUS:-8}"
MINIKUBE_MEMORY="${MINIKUBE_MEMORY:-12288}"

# wait_for_pods — wait for at least one matching pod, then for all to be Ready.
wait_for_pods() {
  local label="$1"
  echo "  Waiting for pods with label ${label} to appear..."
  until kubectl --context "${PROFILE}" -n "${NAMESPACE}" get pod -l "${label}" --no-headers 2>/dev/null | grep -q .; do
    sleep 5
  done
  echo "  Waiting for pods with label ${label} to be Ready (timeout: ${WAIT_TIMEOUT})..."
  local deadline=$((SECONDS + ${WAIT_TIMEOUT%s}))
  while true; do
    if kubectl --context "${PROFILE}" -n "${NAMESPACE}" wait --for=condition=Ready pod -l "${label}" --timeout=15s 2>/dev/null; then
      echo "  ✓ Pods with label ${label} are Ready"; return 0; fi
    if [ $SECONDS -ge $deadline ]; then
      echo "  ✗ Timed out waiting for pods with label ${label}"
      kubectl --context "${PROFILE}" -n "${NAMESPACE}" describe pod -l "${label}" | tail -30
      return 1; fi
    echo "  [$(date +%H:%M:%S)] Pods with label ${label}:"
    kubectl --context "${PROFILE}" -n "${NAMESPACE}" get pod -l "${label}" -o wide --no-headers 2>/dev/null || true
  done
}

# apply_secret — create-or-update a generic secret in NAMESPACE from kubectl
# create secret generic arguments.
apply_secret() {
  kubectl --context "${PROFILE}" -n "${NAMESPACE}" create secret generic "$@" \
    --dry-run=client -o yaml | kubectl --context "${PROFILE}" apply -f - >/dev/null
}

# e2e_preflight — the host tools every setup needs, and a licence source.
e2e_preflight() {
  for bin in minikube kubectl helm docker openssl keytool; do
    command -v "$bin" >/dev/null 2>&1 || { echo "FATAL: ${bin} is required but not on PATH"; exit 1; }
  done

  # The licence is the one input with no in-cluster substitute (from hot-reload).
  if [ -n "${GATEWAY_LICENSE_KEY:-}" ]; then
    echo "  ✓ using licence from GATEWAY_LICENSE_KEY"
  elif [ -n "${GATEWAY_LICENSE_GCP_SECRET:-}" ]; then
    command -v gcloud >/dev/null 2>&1 || { echo "FATAL: GATEWAY_LICENSE_GCP_SECRET set but gcloud not on PATH" >&2; exit 1; }
    gcloud auth print-access-token >/dev/null 2>&1 || { echo "FATAL: no active gcloud credential to read ${GATEWAY_LICENSE_GCP_SECRET}" >&2; exit 1; }
    echo "  ✓ gcloud credential present; licence from GCP secret ${GATEWAY_LICENSE_GCP_SECRET}"
  else
    command -v aws >/dev/null 2>&1 || { echo "FATAL: GATEWAY_LICENSE_KEY unset and aws CLI not on PATH for ${LICENSE_SECRET_ID}" >&2; exit 1; }
    aws sts get-caller-identity >/dev/null 2>&1 || {
      echo "FATAL: GATEWAY_LICENSE_KEY unset and no working AWS credentials to read ${LICENSE_SECRET_ID}." >&2
      echo "       Authenticate (e.g. 'sso') or export GATEWAY_LICENSE_KEY with a CP Enterprise licence." >&2
      exit 1; }
    echo "  ✓ AWS credentials present; licence from ${LICENSE_SECRET_ID}"
  fi
}

# e2e_start_minikube — start (or reuse) the PROFILE minikube cluster and point
# docker at its daemon. Sets KUBECONFIG_PATH. The runtime is docker unless
# E2E_CONTAINER_RUNTIME says otherwise: newer minikube releases default the
# docker driver to containerd, where `minikube docker-env` (and so
# e2e_pull_images) cannot work.
e2e_start_minikube() {
  if minikube status --profile "${PROFILE}" &>/dev/null; then
    echo "Reusing existing minikube profile '${PROFILE}'..."
  else
    echo "Starting minikube..."
    minikube start --profile "${PROFILE}" --driver=docker \
      --container-runtime="${E2E_CONTAINER_RUNTIME:-docker}" \
      --cpus="${MINIKUBE_CPUS}" --memory="${MINIKUBE_MEMORY}" \
      --disk-size=25g --kubernetes-version=v1.30.0
  fi
  eval "$(minikube docker-env --profile "${PROFILE}" 2>/dev/null || true)"
  KUBECONFIG_PATH="${HOME}/.kube/config"
}

# e2e_pull_images — pre-pull the gateway and CP images into minikube's daemon.
e2e_pull_images() {
  echo "Pulling gateway image..."
  docker pull "${GATEWAY_IMAGE}" >/dev/null
  echo "Pre-pulling public images in background..."
  docker pull "docker.io/confluentinc/cp-server:${CP_SERVER_TAG}" &>/dev/null &
  docker pull "docker.io/${INIT_IMAGE}" &>/dev/null &
  docker pull "docker.io/alpine:3.20" &>/dev/null &
}

# e2e_install_operator — namespace, the CFK operator (chart from Confluent's
# public Helm repo), and the guard that the installed Gateway CRD can express
# hot reload.
e2e_install_operator() {
  kubectl --context "${PROFILE}" apply -f "${E2E_MANIFESTS_DIR}/namespace.yaml"

  echo "Installing CFK operator (chart ${CFK_CHART_VERSION})..."
  if helm status confluent-operator --namespace "${NAMESPACE}" --kube-context "${PROFILE}" &>/dev/null; then
    echo "CFK operator already installed, skipping..."
  else
    helm install confluent-operator confluent-for-kubernetes \
      --repo "${CFK_CHART_REPO}" --version "${CFK_CHART_VERSION}" \
      --namespace "${NAMESPACE}" --kube-context "${PROFILE}" \
      --set namespaced=false \
      --wait --timeout "${WAIT_TIMEOUT}"
  fi
  wait_for_pods "app=confluent-operator"

  # Fail loudly if the CRD cannot express hot reload, rather than letting kcp
  # quietly pick rollout verification (guard copied from hot-reload/setup.sh).
  if [ -z "$(kubectl --context "${PROFILE}" get crd gateways.platform.confluent.io \
        -o jsonpath='{.spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.configId}' 2>/dev/null)" ]; then
    echo "FATAL: the installed Gateway CRD does not declare spec.configId — hot reload cannot be verified" >&2
    exit 1
  fi
  echo "  ✓ installed CRD declares spec.configId"
}

# e2e_create_credentials — the CP credential secrets and the CA keypair the
# destination's auto-generated certs are signed with (before destination Kafka).
e2e_create_credentials() {
  echo "Creating credentials..."
  kubectl --context "${PROFILE}" apply -f "${E2E_MANIFESTS_DIR}/source-credentials.yaml"
  kubectl --context "${PROFILE}" apply -f "${E2E_MANIFESTS_DIR}/destination-credentials.yaml"
  if ! kubectl --context "${PROFILE}" -n "${NAMESPACE}" get secret ca-pair-sslcerts &>/dev/null; then
    echo "Generating CA keypair for auto-generated TLS certs..."
    CA_DIR="$(mktemp -d)"
    openssl req -x509 -newkey rsa:2048 -keyout "${CA_DIR}/ca-key.pem" -out "${CA_DIR}/ca-cert.pem" \
      -days 365 -nodes -subj "/CN=KCPTBMTestCA" 2>/dev/null
    kubectl --context "${PROFILE}" -n "${NAMESPACE}" create secret tls ca-pair-sslcerts \
      --cert="${CA_DIR}/ca-cert.pem" --key="${CA_DIR}/ca-key.pem"
    rm -rf "${CA_DIR}"
  fi
}

# e2e_deploy_kafka — KRaft controllers, then the source (PLAINTEXT) and
# destination (SASL_SSL) brokers, each pair in parallel. A suite whose source
# broker needs more than the shared manifest gives (reversible-static) sets
# E2E_SOURCE_KAFKA_MANIFEST to its own; unset, the shared one is used.
e2e_deploy_kafka() {
  local p1 p2
  local source_kafka_manifest="${E2E_SOURCE_KAFKA_MANIFEST:-${E2E_MANIFESTS_DIR}/source-kafka.yaml}"
  echo "Deploying KRaft controllers..."
  kubectl --context "${PROFILE}" apply -f "${E2E_MANIFESTS_DIR}/source-kraftcontroller.yaml"
  kubectl --context "${PROFILE}" apply -f "${E2E_MANIFESTS_DIR}/destination-kraftcontroller.yaml"
  wait_for_pods "app=source-kraftcontroller" & p1=$!
  wait_for_pods "app=destination-kraftcontroller" & p2=$!
  { wait "$p1" && wait "$p2"; } || { echo "FATAL: KRaft controllers failed to start"; exit 1; }

  echo "Deploying Kafka brokers..."
  kubectl --context "${PROFILE}" apply -f "${source_kafka_manifest}"
  kubectl --context "${PROFILE}" apply -f "${E2E_MANIFESTS_DIR}/destination-kafka.yaml"
  wait_for_pods "app=source-kafka" & p1=$!
  wait_for_pods "app=destination-kafka" & p2=$!
  { wait "$p1" && wait "$p2"; } || { echo "FATAL: Kafka brokers failed to start"; exit 1; }
}

# create_license_secret — the licence JWT reaches the cluster through a pipe —
# never argv, temp file, or echo (from hot-reload/setup.sh).
create_license_secret() {
  local manifest
  if [ -n "${GATEWAY_LICENSE_KEY:-}" ]; then
    manifest="$(printf '%s' "${GATEWAY_LICENSE_KEY}" \
      | kubectl --context "${PROFILE}" -n "${NAMESPACE}" create secret generic gateway-license \
          --from-file=license.txt=/dev/stdin --dry-run=client -o yaml)"
  elif [ -n "${GATEWAY_LICENSE_GCP_SECRET:-}" ]; then
    manifest="$(gcloud secrets versions access latest --secret="${GATEWAY_LICENSE_GCP_SECRET}" \
      | kubectl --context "${PROFILE}" -n "${NAMESPACE}" create secret generic gateway-license \
          --from-file=license.txt=/dev/stdin --dry-run=client -o yaml)"
  else
    manifest="$(aws secretsmanager get-secret-value --secret-id "${LICENSE_SECRET_ID}" \
        --region "${AWS_REGION}" --query SecretString --output text \
      | kubectl --context "${PROFILE}" -n "${NAMESPACE}" create secret generic gateway-license \
          --from-file=license.txt=/dev/stdin --dry-run=client -o yaml)"
  fi
  printf '%s' "${manifest}" | kubectl --context "${PROFILE}" apply -f - >/dev/null
}

# e2e_install_licence — the gateway-license secret, contents never logged.
e2e_install_licence() {
  echo "Installing gateway licence..."
  create_license_secret
  echo "  ✓ secret/gateway-license created (contents not logged)"
}

# e2e_create_client_tls — self-signed server keystore for the gateway's
# client->gateway TLS. A dynamic route mandates host/SNI, which mandates client
# TLS, so the secret must exist and hold a valid keystore or the gateway
# crashloops. Written under RENDERED_DIR (gitignored), never committed. Needs
# GATEWAY_NAME.
e2e_create_client_tls() {
  mkdir -p "${RENDERED_DIR}"
  if ! kubectl --context "${PROFILE}" -n "${NAMESPACE}" get secret client-tls &>/dev/null; then
    echo "Generating gateway client-tls keystore..."
    KS="${RENDERED_DIR}/gateway-keystore.jks"
    rm -f "${KS}"
    keytool -genkeypair -alias gateway -keyalg RSA -keysize 2048 -validity 365 \
      -dname "CN=tbm-gateway" \
      -ext "SAN=dns:bootstrap.gw.local,dns:*.gw.local,dns:${GATEWAY_NAME}.${NAMESPACE}.svc.cluster.local" \
      -keystore "${KS}" -storepass changeit -keypass changeit -storetype JKS >/dev/null 2>&1
    # CFK requires the key=value form, not a bare password.
    printf 'jksPassword=changeit' > "${RENDERED_DIR}/jksPassword.txt"
    kubectl --context "${PROFILE}" -n "${NAMESPACE}" create secret generic client-tls \
      --from-file=keystore.jks="${KS}" \
      --from-file=jksPassword.txt="${RENDERED_DIR}/jksPassword.txt"
  fi
}

# e2e_create_rest_credentials_secret — the destination REST/SASL credential for
# a runner pod, as the tbm-rest-credentials Secret. Kept off every kubectl exec
# argv (apiserver audit-log leak): a runner consumes it via pod-spec env
# valueFrom this Secret, and rendered manifests carry it as in-pod files.
e2e_create_rest_credentials_secret() {
  kubectl --context "${PROFILE}" -n "${NAMESPACE}" create secret generic tbm-rest-credentials \
    --from-literal=username="${DEST_SASL_USER}" \
    --from-literal=password="${DEST_SASL_PASSWORD}" \
    --dry-run=client -o yaml | kubectl --context "${PROFILE}" apply -f - >/dev/null
}

# e2e_apply_rest_class — the KafkaRestClass pair the ClusterLink CR references.
e2e_apply_rest_class() {
  kubectl --context "${PROFILE}" apply -f "${E2E_MANIFESTS_DIR}/kafka-rest-class.yaml"
}

# e2e_stage_swap_auth_secrets — the secrets a route's swap auth to the SASL_SSL
# destination reads (ported from migration/setup.sh): destination-kafka-tls (the
# truststore the gateway verifies destination-kafka's serving cert with, copied
# from the CFK-generated JKS), plain-jaas, and the file-store mapping that swaps
# an anonymous client for the destination SASL/PLAIN credential.
e2e_stage_swap_auth_secrets() {
  echo "Staging static-route swap-auth secrets (destination-kafka-tls, plain-jaas, file-store)..."
  # destination-kafka-tls: the truststore the gateway uses to verify destination-kafka's
  # serving cert, copied from the CFK-generated JKS (destination-kafka runs tls.autoGeneratedCerts).
  GENERATED_JKS="destination-kafka-generated-jks"
  kubectl --context "${PROFILE}" -n "${NAMESPACE}" get secret "${GENERATED_JKS}" &>/dev/null || {
    echo "FATAL: expected CFK-generated secret ${GENERATED_JKS} (destination-kafka tls.autoGeneratedCerts)" >&2; exit 1; }
  TS_DIR="$(mktemp -d)"
  kubectl --context "${PROFILE}" -n "${NAMESPACE}" get secret "${GENERATED_JKS}" -o 'jsonpath={.data.truststore\.jks}' | base64 -d > "${TS_DIR}/truststore.jks"
  kubectl --context "${PROFILE}" -n "${NAMESPACE}" get secret "${GENERATED_JKS}" -o 'jsonpath={.data.jksPassword\.txt}' | base64 -d > "${TS_DIR}/jksPassword.txt"
  apply_secret destination-kafka-tls --from-file=truststore.jks="${TS_DIR}/truststore.jks" --from-file=jksPassword.txt="${TS_DIR}/jksPassword.txt"
  rm -rf "${TS_DIR}"
  # JAAS template + file-store mapping: the swap route accepts anonymous clients and
  # swaps their identity for the real destination SASL/PLAIN credentials.
  apply_secret plain-jaas --from-literal=plain-jaas.conf='org.apache.kafka.common.security.plain.PlainLoginModule required username="%s" password="%s";'
  apply_secret file-store-config --from-literal=separator="/"
  apply_secret file-store-noauth-credentials --from-literal=ANONYMOUS="${DEST_SASL_USER}/${DEST_SASL_PASSWORD}"
}

# e2e_deploy_gateway TEMPLATE [SED_ARG...] — render TEMPLATE into RENDERED_DIR
# with the common placeholders (__GATEWAY_NAME__, __REPLICAS__,
# __GATEWAY_IMAGE__, __INIT_IMAGE__, __ROUTE_NAME__) and the suite's own sed
# arguments, apply it, wait for its pods, and fail unless the gateway accepted
# the licence as Enterprise. Needs GATEWAY_NAME, GATEWAY_REPLICAS, ROUTE_NAME.
e2e_deploy_gateway() {
  local template="$1"; shift
  local rendered
  rendered="${RENDERED_DIR}/$(basename "${template}")"
  mkdir -p "${RENDERED_DIR}"
  sed -e "s/__GATEWAY_NAME__/${GATEWAY_NAME}/g" \
      -e "s/__REPLICAS__/${GATEWAY_REPLICAS}/g" \
      -e "s|__GATEWAY_IMAGE__|${GATEWAY_IMAGE}|g" \
      -e "s|__INIT_IMAGE__|${INIT_IMAGE}|g" \
      -e "s/__ROUTE_NAME__/${ROUTE_NAME}/g" \
      "$@" "${template}" > "${rendered}"
  kubectl --context "${PROFILE}" -n "${NAMESPACE}" apply -f "${rendered}"
  echo "Waiting for ${GATEWAY_REPLICAS} gateway pod(s) to be Ready..."
  wait_for_pods "app=${GATEWAY_NAME}"
  echo "Checking the gateway accepted the licence..."
  if kubectl --context "${PROFILE}" -n "${NAMESPACE}" logs -l "app=${GATEWAY_NAME}" --tail=-1 2>/dev/null | grep -qi "Hot-reload feature is not enabled"; then
    echo "FATAL: gateway reports 'Hot-reload feature is not enabled' - licence not accepted as Enterprise." >&2
    exit 1
  fi
  echo "  OK: no trial-mode hot-reload warning in gateway logs"
}

# e2e_create_gateway_truststore SECRET — a JKS truststore (password changeit)
# trusting the gateway's self-signed client-tls certificate, as SECRET, for the
# runner's clients.
e2e_create_gateway_truststore() {
  echo "Building the client truststore from the gateway keystore..."
  local dir
  dir="$(mktemp -d)"
  kubectl --context "${PROFILE}" -n "${NAMESPACE}" get secret client-tls -o 'jsonpath={.data.keystore\.jks}' | base64 -d > "${dir}/keystore.jks"
  keytool -exportcert -alias gateway -keystore "${dir}/keystore.jks" -storepass changeit \
    -rfc -file "${dir}/gateway.pem" >/dev/null 2>&1
  keytool -importcert -noprompt -alias gateway -file "${dir}/gateway.pem" \
    -keystore "${dir}/truststore.jks" -storepass changeit -storetype JKS >/dev/null 2>&1
  apply_secret "$1" --from-file=truststore.jks="${dir}/truststore.jks"
  rm -rf "${dir}"
}

# e2e_deploy_runner TEMPLATE TOOL... — render the runner pod from TEMPLATE with
# __GATEWAY_IP__ (the gateway Service's ClusterIP, which its hostAliases point
# the route's SNI names at), apply it, wait for it, and fail unless every TOOL
# is on its PATH. Needs GATEWAY_NAME and RUNNER.
e2e_deploy_runner() {
  local template="$1"; shift
  local ip="" rendered
  rendered="${RENDERED_DIR}/$(basename "${template}")"
  for _ in $(seq 1 60); do
    ip="$(kubectl --context "${PROFILE}" -n "${NAMESPACE}" get svc "${GATEWAY_NAME}" -o jsonpath='{.spec.clusterIP}' 2>/dev/null || true)"
    [ -n "${ip}" ] && break
    sleep 5
  done
  [ -n "${ip}" ] || { echo "FATAL: gateway Service ${GATEWAY_NAME} has no ClusterIP" >&2; exit 1; }
  echo "Deploying the ${RUNNER} pod (gateway Service ${ip})..."
  sed -e "s/__GATEWAY_IP__/${ip}/g" "${template}" > "${rendered}"
  kubectl --context "${PROFILE}" apply -f "${rendered}"
  wait_for_pods "app=${RUNNER}"
  local tool
  for tool in "$@"; do
    kubectl --context "${PROFILE}" -n "${NAMESPACE}" exec "${RUNNER}" -- sh -c "command -v ${tool}" >/dev/null 2>&1 || {
      echo "FATAL: ${tool} is not on the PATH of the ${RUNNER} image (cp-server:${CP_SERVER_TAG})" >&2; exit 1; }
  done
  echo "  OK: ${RUNNER} has $*"
}

# e2e_require_min_records BOOTSTRAP MIN TOPIC... — fail unless every partition
# of every TOPIC holds at least MIN records. Needs RUNNER.
e2e_require_min_records() {
  local bootstrap="$1" min="$2"; shift 2
  local t offsets
  for t in "$@"; do
    offsets="$(kubectl --context "${PROFILE}" -n "${NAMESPACE}" exec "${RUNNER}" -- kafka-get-offsets --bootstrap-server "${bootstrap}" --topic "${t}" 2>/dev/null)"
    echo "${offsets}" | awk -F: -v min="${min}" -v t="${t}" '
      NF == 3 { n++; if ($3 < min) { print "FATAL: " t " partition " $2 " has only " $3 " records" > "/dev/stderr"; bad = 1 } }
      END { if (n == 0) { print "FATAL: no offsets read for " t > "/dev/stderr"; bad = 1 } exit bad }'
  done
  echo "  OK: every link-topic partition holds at least ${min} records"
}

# e2e_check_gateway_metadata TRUSTSTORE TOPIC — list topics through the gateway
# from the runner, trusting the gateway with TRUSTSTORE (an in-pod path), and
# fail unless TOPIC is listed. Needs RUNNER and GATEWAY_BOOTSTRAP.
e2e_check_gateway_metadata() {
  echo "Listing topics through the gateway (${GATEWAY_BOOTSTRAP})..."
  local listed
  kubectl --context "${PROFILE}" -n "${NAMESPACE}" exec "${RUNNER}" -- sh -c \
    'printf "security.protocol=SSL\nssl.truststore.location=%s\nssl.truststore.password=changeit\n" "$1" > /workspace/gw-client.properties' _ "$1"
  listed="$(kubectl --context "${PROFILE}" -n "${NAMESPACE}" exec "${RUNNER}" -- kafka-topics --bootstrap-server "${GATEWAY_BOOTSTRAP}" \
    --command-config /workspace/gw-client.properties --list 2>/dev/null || true)"
  echo "${listed}" | grep -qx "$2" || {
    echo "FATAL: a metadata call through the gateway did not list $2; got:" >&2
    echo "${listed}" >&2
    exit 1; }
  echo "  OK: metadata through the gateway lists the link topics"
}

# e2e_write_credential_files — the credential files the suites' manifests name
# (run-suite.sh copies them into the runner): the source's (PLAINTEXT), the
# destination's SASL_SSL credential, and the link's REST credential.
e2e_write_credential_files() {
  mkdir -p "${RENDERED_DIR}"
  printf 'unauthenticated_plaintext: {}\n' > "${RENDERED_DIR}/source-creds.yaml"
  printf 'sasl_plain:\n  username: "%s"\n  password: "%s"\n  tls: true\ninsecure_skip_tls_verify: true\n' \
    "${DEST_SASL_USER}" "${DEST_SASL_PASSWORD}" > "${RENDERED_DIR}/dest-kafka-creds.yaml"
  printf 'api_key: "%s"\napi_secret: "%s"\n' \
    "${DEST_SASL_USER}" "${DEST_SASL_PASSWORD}" > "${RENDERED_DIR}/link-creds.yaml"
  chmod 600 "${RENDERED_DIR}"/*-creds.yaml
}

# e2e_write_env_file PREFIX KEY=VALUE... — ENV_FILE, the settings run-suite.sh
# reads, one PREFIX_KEY=VALUE line each. It must hold no secret.
e2e_write_env_file() {
  local prefix="$1" kv; shift
  {
    echo "# Generated by setup.sh - do not edit. Contains no secrets."
    for kv in "$@"; do echo "${prefix}_${kv}"; done
  } > "${ENV_FILE}"
}
