#!/usr/bin/env bash
# Stands up the live topology for the reversible-static suite on its own Minikube
# profile (kcp-e2e-reversible-static, see state.sh): a source CP Kafka
# (PLAINTEXT, plus a SASL/PLAIN listener for the gateway) and a destination CP
# Kafka (SASL_SSL) joined by one bidirectional cluster link created on both
# clusters, a Confluent Gateway with hot reload whose static route clients
# really use, and the rs-runner pod the tests run in.
#
# It ends in the state every test's reset returns to: the link topics written on
# the source and mirrored ACTIVE on the destination, offset sync on with the
# single * LOCAL_MIRROR filter on both copies, and the route static on the source
# domain, unfenced. The shared steps (version pins, minikube, images, operator,
# clusters, licence, client-tls, REST credential, REST class, swap-auth secrets)
# come from ../lib/cp-e2e-env.sh.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MANIFESTS_DIR="${SCRIPT_DIR}/testdata/manifests"
TEMPLATES_DIR="${MANIFESTS_DIR}/templates"
# shellcheck source=state.sh
. "${SCRIPT_DIR}/state.sh"
# shellcheck source=../lib/cp-e2e-env.sh
. "${SCRIPT_DIR}/../lib/cp-e2e-env.sh"
# See the header of this manifest for what the shared source lacks.
E2E_SOURCE_KAFKA_MANIFEST="${MANIFESTS_DIR}/source-kafka.yaml"
E2E_CONTAINER_RUNTIME="${E2E_CONTAINER_RUNTIME:-docker}"

NAMESPACE="confluent"

# --- Gateway / link / topic contract (single source of truth; mirrored into .env) ---
GATEWAY_NAME="${GATEWAY_NAME:-rs-gateway}"
GATEWAY_REPLICAS="${GATEWAY_REPLICAS:-2}"
ROUTE_NAME="${ROUTE_NAME:-rs-route}"
SOURCE_DOMAIN="source-domain"
DEST_DOMAIN="destination-domain"
SOURCE_BOOTSTRAP_ID="SOURCE"
DEST_BOOTSTRAP_ID="DESTINATION"
GATEWAY_BOOTSTRAP="bootstrap.gw.local:9595"
CLUSTER_LINK_NAME="${CLUSTER_LINK_NAME:-rs-link}"
TOPIC_PREFIX="rs-topic-"
LINK_TOPIC_COUNT=4
SOURCE_BOOTSTRAP="source-kafka.${NAMESPACE}.svc.cluster.local:9071"
# The source's SASL/PLAIN listener, used only by the gateway.
SOURCE_GATEWAY_BOOTSTRAP="source-kafka.${NAMESPACE}.svc.cluster.local:9204"
DEST_BOOTSTRAP="destination-kafka.${NAMESPACE}.svc.cluster.local:9071"
SOURCE_REST_ENDPOINT="http://source-kafka.${NAMESPACE}.svc.cluster.local:8090"
DEST_REST_ENDPOINT="http://destination-kafka.${NAMESPACE}.svc.cluster.local:8090"
RUNNER="rs-runner"
# Records written to every link topic before it is mirrored, so seeded offsets
# sit below every partition's high-water mark on both clusters.
SEED_RECORDS=300
MIN_PARTITION_RECORDS=10

# topic_name — zero-padded link topic name for an index (1 -> rs-topic-001).
topic_name() { printf '%s%03d' "${TOPIC_PREFIX}" "$1"; }
# partitions_of — rs-topic-001 has 3 partitions, the rest 1.
partitions_of() { case "$1" in 1) echo 3 ;; *) echo 1 ;; esac; }

k() { kubectl --context "${PROFILE}" -n "${NAMESPACE}" "$@"; }

# dest_rest METHOD URL [BODY] — one destination REST call from the runner pod.
# The credential comes from the pod's own env, so it never appears on this argv.
# Prints the body, then the HTTP status on its own last line.
dest_rest() {
  k exec "${RUNNER}" -- sh -c \
    'curl -sS -w "\n%{http_code}" -u "${KCP_RS_DEST_SASL_USER}:${KCP_RS_DEST_SASL_PASSWORD}" -X "$1" -H "Content-Type: application/json" ${3:+--data "$3"} "$2"' \
    _ "$@"
}

# source_rest METHOD URL [BODY] — the same against the source, which needs no credential.
source_rest() {
  k exec "${RUNNER}" -- sh -c \
    'curl -sS -w "\n%{http_code}" -X "$1" -H "Content-Type: application/json" ${3:+--data "$3"} "$2"' \
    _ "$@"
}

status_of() { tail -n1 <<<"$1"; }
body_of() { sed '$d' <<<"$1"; }

LINK_TOPICS=()
for i in $(seq 1 "${LINK_TOPIC_COUNT}"); do LINK_TOPICS+=("$(topic_name "$i")"); done

echo "=== KCP reversible-static E2E setup ==="
echo "Profile:        ${PROFILE}"
echo "CFK chart:      ${CFK_CHART_VERSION} (${CFK_CHART_REPO})"
echo "Gateway image:  ${GATEWAY_IMAGE} (static route, clients through it)"
echo "Link topics:    ${LINK_TOPICS[*]}"
echo ""

# --- Preflight, minikube, images, operator, credentials, clusters (shared) ---
e2e_preflight
e2e_start_minikube
e2e_pull_images
e2e_install_operator
e2e_create_credentials
# The users of the source's gateway listener: the credential the gateway swaps
# an anonymous client for, the same one the destination accepts.
apply_secret rs-source-gateway-credential \
  --from-literal=plain-users.json="{\"${DEST_SASL_USER}\": \"${DEST_SASL_PASSWORD}\"}"
e2e_deploy_kafka

# --- Secrets: licence, gateway client-tls, runner REST creds (shared) ---
e2e_install_licence
e2e_create_client_tls
e2e_create_rest_credentials_secret
e2e_apply_rest_class

# --- Cluster IDs ---
SOURCE_CLUSTER_ID="$(k get kafka source-kafka -o jsonpath='{.status.clusterID}' 2>/dev/null || echo '')"
DEST_CLUSTER_ID="$(k get kafka destination-kafka -o jsonpath='{.status.clusterID}' 2>/dev/null || echo '')"
[ -n "${SOURCE_CLUSTER_ID}" ] || { echo "FATAL: could not read the source cluster ID" >&2; exit 1; }
[ -n "${DEST_CLUSTER_ID}" ] || { echo "FATAL: could not read the destination cluster ID" >&2; exit 1; }
echo "Source cluster ID: ${SOURCE_CLUSTER_ID}, destination cluster ID: ${DEST_CLUSTER_ID}"

# --- Gateway (static on the source domain, hot reload, swap auth staged for both) ---
e2e_stage_swap_auth_secrets
echo "Rendering + applying the gateway CR (static route on ${SOURCE_DOMAIN})..."
mkdir -p "${RENDERED_DIR}"
GATEWAY_CR="${RENDERED_DIR}/gateway-reversible-static.yaml"
sed -e "s/__GATEWAY_NAME__/${GATEWAY_NAME}/g" \
    -e "s/__REPLICAS__/${GATEWAY_REPLICAS}/g" \
    -e "s|__GATEWAY_IMAGE__|${GATEWAY_IMAGE}|g" \
    -e "s|__INIT_IMAGE__|${INIT_IMAGE}|g" \
    -e "s/__ROUTE_NAME__/${ROUTE_NAME}/g" \
    -e "s/__SOURCE_DOMAIN__/${SOURCE_DOMAIN}/g" \
    -e "s/__DEST_DOMAIN__/${DEST_DOMAIN}/g" \
    -e "s/__SOURCE_BOOTSTRAP_ID__/${SOURCE_BOOTSTRAP_ID}/g" \
    -e "s/__DEST_BOOTSTRAP_ID__/${DEST_BOOTSTRAP_ID}/g" \
    -e "s|__SOURCE_GATEWAY_BOOTSTRAP__|${SOURCE_GATEWAY_BOOTSTRAP}|g" \
    -e "s|__DEST_BOOTSTRAP__|${DEST_BOOTSTRAP}|g" \
    -e "s|__GATEWAY_BOOTSTRAP__|${GATEWAY_BOOTSTRAP}|g" \
    "${TEMPLATES_DIR}/gateway-reversible-static.yaml" > "${GATEWAY_CR}"
k apply -f "${GATEWAY_CR}"
echo "Waiting for ${GATEWAY_REPLICAS} gateway pod(s) to be Ready..."
wait_for_pods "app=${GATEWAY_NAME}"
echo "Checking the gateway accepted the licence..."
if k logs -l "app=${GATEWAY_NAME}" --tail=-1 2>/dev/null | grep -qi "Hot-reload feature is not enabled"; then
  echo "FATAL: gateway reports 'Hot-reload feature is not enabled' - licence not accepted as Enterprise." >&2
  exit 1
fi
echo "  OK: no trial-mode hot-reload warning in gateway logs"

# --- Client truststore: trust the gateway's self-signed client-tls certificate ---
echo "Building the client truststore from the gateway keystore..."
TRUST_DIR="$(mktemp -d)"
k get secret client-tls -o 'jsonpath={.data.keystore\.jks}' | base64 -d > "${TRUST_DIR}/keystore.jks"
keytool -exportcert -alias gateway -keystore "${TRUST_DIR}/keystore.jks" -storepass changeit \
  -rfc -file "${TRUST_DIR}/gateway.pem" >/dev/null 2>&1
keytool -importcert -noprompt -alias gateway -file "${TRUST_DIR}/gateway.pem" \
  -keystore "${TRUST_DIR}/truststore.jks" -storepass changeit -storetype JKS >/dev/null 2>&1
apply_secret rs-gw-truststore --from-file=truststore.jks="${TRUST_DIR}/truststore.jks"
rm -rf "${TRUST_DIR}"

# --- Runner pod: hostAliases point the route's SNI names at the gateway Service ---
GATEWAY_IP=""
for _ in $(seq 1 60); do
  GATEWAY_IP="$(k get svc "${GATEWAY_NAME}" -o jsonpath='{.spec.clusterIP}' 2>/dev/null || true)"
  [ -n "${GATEWAY_IP}" ] && break
  sleep 5
done
[ -n "${GATEWAY_IP}" ] || { echo "FATAL: gateway Service ${GATEWAY_NAME} has no ClusterIP" >&2; exit 1; }
echo "Deploying the ${RUNNER} pod (gateway Service ${GATEWAY_IP})..."
sed -e "s/__GATEWAY_IP__/${GATEWAY_IP}/g" "${TEMPLATES_DIR}/rs-runner.yaml" > "${RENDERED_DIR}/rs-runner.yaml"
kubectl --context "${PROFILE}" apply -f "${RENDERED_DIR}/rs-runner.yaml"
wait_for_pods "app=${RUNNER}"
for tool in python3 curl kafka-console-producer kafka-console-consumer kafka-get-offsets kafka-topics kafka-verifiable-producer kafka-verifiable-consumer; do
  k exec "${RUNNER}" -- sh -c "command -v ${tool}" >/dev/null 2>&1 || {
    echo "FATAL: ${tool} is not on the PATH of the ${RUNNER} image (cp-server:${CP_SERVER_TAG})" >&2; exit 1; }
done
echo "  OK: ${RUNNER} has python3, curl and the Kafka client tools"

# --- REST reachable on both clusters from the runner ---
echo "Checking both clusters' REST APIs answer from the runner..."
rest_ok=""
for _ in $(seq 1 60); do
  src="$(source_rest GET "${SOURCE_REST_ENDPOINT}/kafka/v3/clusters/${SOURCE_CLUSTER_ID}" 2>/dev/null || true)"
  dst="$(dest_rest GET "${DEST_REST_ENDPOINT}/kafka/v3/clusters/${DEST_CLUSTER_ID}" 2>/dev/null || true)"
  if [ "$(status_of "${src}")" = "200" ] && [ "$(status_of "${dst}")" = "200" ]; then rest_ok=1; break; fi
  sleep 5
done
[ -n "${rest_ok}" ] || {
  echo "FATAL: REST not reachable from ${RUNNER}: source ${SOURCE_REST_ENDPOINT} answered $(status_of "${src:-}"), destination ${DEST_REST_ENDPOINT} answered $(status_of "${dst:-}")" >&2
  exit 1; }
echo "  OK: ${SOURCE_REST_ENDPOINT} (no auth) and ${DEST_REST_ENDPOINT} (basic auth)"

# --- Source topics and their records ---
# Created over the Kafka protocol rather than as KafkaTopic CRs: CFK must not
# manage a topic that turns into a mirror when it is reversed.
echo "Creating ${LINK_TOPIC_COUNT} link topics on the source..."
for i in $(seq 1 "${LINK_TOPIC_COUNT}"); do
  k exec "${RUNNER}" -- kafka-topics --bootstrap-server "${SOURCE_BOOTSTRAP}" --create --if-not-exists \
    --topic "$(topic_name "$i")" --partitions "$(partitions_of "$i")" --replication-factor 1 >/dev/null
done
# Keyed records spread over every partition (murmur2 of k0..k299 is fixed, so the
# spread is the same on every run). A topic that already holds records (a re-run)
# is left alone: it may no longer be writable on the source.
echo "Writing ${SEED_RECORDS} records to each empty link topic on the source..."
for t in "${LINK_TOPICS[@]}"; do
  total="$(k exec "${RUNNER}" -- kafka-get-offsets --bootstrap-server "${SOURCE_BOOTSTRAP}" --topic "${t}" 2>/dev/null \
    | awk -F: 'NF == 3 { s += $3 } END { print s + 0 }')"
  [ "${total}" -gt 0 ] && continue
  seq 0 $((SEED_RECORDS - 1)) | awk '{print "k" $1 ":v" $1}' \
    | k exec -i "${RUNNER}" -- kafka-console-producer --bootstrap-server "${SOURCE_BOOTSTRAP}" \
        --topic "${t}" --property parse.key=true --property key.separator=: >/dev/null
done
for t in "${LINK_TOPICS[@]}"; do
  offsets="$(k exec "${RUNNER}" -- kafka-get-offsets --bootstrap-server "${SOURCE_BOOTSTRAP}" --topic "${t}" 2>/dev/null)"
  echo "${offsets}" | awk -F: -v min="${MIN_PARTITION_RECORDS}" -v t="${t}" '
    NF == 3 { n++; if ($3 < min) { print "FATAL: " t " partition " $2 " has only " $3 " records" > "/dev/stderr"; bad = 1 } }
    END { if (n == 0) { print "FATAL: no offsets read for " t > "/dev/stderr"; bad = 1 } exit bad }'
done
echo "  OK: every link-topic partition holds at least ${MIN_PARTITION_RECORDS} records"

# --- The bidirectional link, one copy on each cluster ---
# The destination copy reaches the source's PLAINTEXT listener; the source copy
# reaches the destination's SASL_SSL listener with the destination credential,
# trusting the CA the destination's generated certificates are signed with.
echo "Creating the bidirectional link ${CLUSTER_LINK_NAME} on both clusters..."
CA_PEM="$(mktemp)"
k get secret ca-pair-sslcerts -o 'jsonpath={.data.tls\.crt}' | base64 -d > "${CA_PEM}"
k exec -i "${RUNNER}" -- sh -c 'cat > /workspace/dest-ca.pem' < "${CA_PEM}"
rm -f "${CA_PEM}"
k exec -i "${RUNNER}" -- python3 - --rest "${DEST_REST_ENDPOINT}" --cluster-id "${DEST_CLUSTER_ID}" \
  --link "${CLUSTER_LINK_NAME}" --remote-cluster-id "${SOURCE_CLUSTER_ID}" --bootstrap "${SOURCE_BOOTSTRAP}" \
  --rest-auth < "${SCRIPT_DIR}/testdata/create-link.py"
k exec -i "${RUNNER}" -- python3 - --rest "${SOURCE_REST_ENDPOINT}" --cluster-id "${SOURCE_CLUSTER_ID}" \
  --link "${CLUSTER_LINK_NAME}" --remote-cluster-id "${DEST_CLUSTER_ID}" --bootstrap "${DEST_BOOTSTRAP}" \
  --remote-sasl-ssl-ca /workspace/dest-ca.pem < "${SCRIPT_DIR}/testdata/create-link.py"

# --- Mirrors on the destination ---
dest_mirrors="${DEST_REST_ENDPOINT}/kafka/v3/clusters/${DEST_CLUSTER_ID}/links/${CLUSTER_LINK_NAME}/mirrors"
echo "Mirroring the link topics on the destination..."
for t in "${LINK_TOPICS[@]}"; do
  resp="$(dest_rest POST "${dest_mirrors}" "{\"source_topic_name\":\"${t}\"}")"
  code="$(status_of "${resp}")"
  # 409, or cp-server's 400 "already exists": the mirror already exists (a re-run).
  case "${code}" in
    200 | 201 | 204 | 409) ;;
    400) grep -qi "already exists" <<<"$(body_of "${resp}")" || {
      echo "FATAL: mirroring ${t} on the destination: HTTP 400: $(body_of "${resp}")" >&2; exit 1; } ;;
    *) echo "FATAL: mirroring ${t} on the destination: HTTP ${code}: $(body_of "${resp}")" >&2; exit 1 ;;
  esac
done
echo "Waiting for the ${LINK_TOPIC_COUNT} mirrors to be ACTIVE on the destination..."
active=0
for _ in $(seq 1 60); do
  active="$(body_of "$(dest_rest GET "${dest_mirrors}" 2>/dev/null)" | grep -o '"mirror_status": *"ACTIVE"' | wc -l | tr -d ' ')" || active=0
  [ "${active:-0}" -ge "${LINK_TOPIC_COUNT}" ] && break
  sleep 5
done
[ "${active:-0}" -ge "${LINK_TOPIC_COUNT}" ] || { echo "FATAL: only ${active} of ${LINK_TOPIC_COUNT} mirrors are ACTIVE on the destination" >&2; exit 1; }
echo "  OK: every link mirror is ACTIVE on the destination"

# --- Prove clients can talk through the gateway (metadata call) ---
echo "Listing topics through the gateway (${GATEWAY_BOOTSTRAP})..."
k exec "${RUNNER}" -- sh -c 'printf "security.protocol=SSL\nssl.truststore.location=/etc/rs-gw-trust/truststore.jks\nssl.truststore.password=changeit\n" > /workspace/gw-client.properties'
listed="$(k exec "${RUNNER}" -- kafka-topics --bootstrap-server "${GATEWAY_BOOTSTRAP}" \
  --command-config /workspace/gw-client.properties --list 2>/dev/null || true)"
echo "${listed}" | grep -qx "$(topic_name 1)" || {
  echo "FATAL: a metadata call through the gateway did not list $(topic_name 1); got:" >&2
  echo "${listed}" >&2
  exit 1; }
echo "  OK: metadata through the gateway lists the link topics"

# Credentials are files, not inline blocks; run.sh copies them into the runner.
# The source REST API is unauthenticated and ignores the placeholder.
printf 'unauthenticated_plaintext: {}\n' > "${RENDERED_DIR}/source-creds.yaml"
printf 'sasl_plain:\n  username: "%s"\n  password: "%s"\n  tls: true\ninsecure_skip_tls_verify: true\n' \
  "${DEST_SASL_USER}" "${DEST_SASL_PASSWORD}" > "${RENDERED_DIR}/dest-kafka-creds.yaml"
printf 'api_key: "%s"\napi_secret: "%s"\n' \
  "${DEST_SASL_USER}" "${DEST_SASL_PASSWORD}" > "${RENDERED_DIR}/link-creds.yaml"
printf 'basic:\n  username: ignored\n  password: ignored\n' > "${RENDERED_DIR}/source-link-creds.yaml"
chmod 600 "${RENDERED_DIR}"/*-creds.yaml

# --- Write .env (no secrets: the SASL password lives only in the k8s Secret) ---
{
  echo "# Generated by setup.sh - do not edit. Contains no secrets."
  echo "KCP_RS_KUBE_CONTEXT=${PROFILE}"
  echo "KCP_RS_NAMESPACE=${NAMESPACE}"
  echo "KCP_RS_RUNNER_POD=${RUNNER}"
  echo "KCP_RS_GATEWAY_NAME=${GATEWAY_NAME}"
  echo "KCP_RS_ROUTE_NAME=${ROUTE_NAME}"
  echo "KCP_RS_SOURCE_DOMAIN=${SOURCE_DOMAIN}"
  echo "KCP_RS_SOURCE_BOOTSTRAP_ID=${SOURCE_BOOTSTRAP_ID}"
  echo "KCP_RS_DEST_DOMAIN=${DEST_DOMAIN}"
  echo "KCP_RS_DEST_BOOTSTRAP_ID=${DEST_BOOTSTRAP_ID}"
  echo "KCP_RS_SOURCE_BOOTSTRAP=${SOURCE_BOOTSTRAP}"
  echo "KCP_RS_DEST_BOOTSTRAP=${DEST_BOOTSTRAP}"
  echo "KCP_RS_GATEWAY_BOOTSTRAP=${GATEWAY_BOOTSTRAP}"
  echo "KCP_RS_SOURCE_REST_ENDPOINT=${SOURCE_REST_ENDPOINT}"
  echo "KCP_RS_DEST_REST_ENDPOINT=${DEST_REST_ENDPOINT}"
  echo "KCP_RS_SOURCE_CLUSTER_ID=${SOURCE_CLUSTER_ID}"
  echo "KCP_RS_DEST_CLUSTER_ID=${DEST_CLUSTER_ID}"
  echo "KCP_RS_CLUSTER_LINK_NAME=${CLUSTER_LINK_NAME}"
  echo "KCP_RS_TOPIC_PREFIX=${TOPIC_PREFIX}"
  echo "KCP_RS_TOPIC_COUNT=${LINK_TOPIC_COUNT}"
} > "${ENV_FILE}"

echo ""
echo "=== Setup complete ==="
echo "Environment written to ${ENV_FILE}"
k get pods
echo ""
echo "Run tests with: make test-reversible-static-run"
