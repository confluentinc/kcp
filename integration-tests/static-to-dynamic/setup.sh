#!/usr/bin/env bash
# Stands up the live topology for the static-to-dynamic suite on its own
# Minikube profile (kcp-e2e-s2d-<mode>, see state.sh): a source CP Kafka
# (PLAINTEXT) and a destination CP Kafka (SASL_SSL) linked by one ClusterLink
# with consumer offset sync off and no mirrors, a Confluent Gateway (hot reload
# on or off, by GATEWAY_MODE) that clients really use, and the s2d-runner pod
# the tests run in.
#
# It ends in the state spec.staticToDynamicConversion converts from: the route
# static on the source domain, with the destination's swap auth already staged
# on it. Nothing is migrated, so no mirror is promoted. The shared steps
# (version pins, minikube, images, operator, clusters, licence, client-tls,
# REST credential, REST class, swap-auth secrets) come from
# ../lib/cp-e2e-env.sh, which the idempotent-fsm and route-conversion suites
# source too.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TEMPLATES_DIR="${SCRIPT_DIR}/testdata/manifests/templates"
# shellcheck source=state.sh
. "${SCRIPT_DIR}/state.sh"
# shellcheck source=../lib/cp-e2e-env.sh
. "${SCRIPT_DIR}/../lib/cp-e2e-env.sh"

NAMESPACE="confluent"

# --- Gateway / link / topic contract (single source of truth; mirrored into .env) ---
GATEWAY_NAME="${GATEWAY_NAME:-s2d-gateway}"
GATEWAY_REPLICAS="${GATEWAY_REPLICAS:-2}"
ROUTE_NAME="${ROUTE_NAME:-s2d-route}"
SOURCE_DOMAIN="source-domain"
DEST_DOMAIN="destination-domain"
SOURCE_BOOTSTRAP_ID="SOURCE"
DEST_BOOTSTRAP_ID="DESTINATION"
GATEWAY_BOOTSTRAP="bootstrap.gw.local:9595"
CLUSTER_LINK_NAME="${CLUSTER_LINK_NAME:-s2d-link}"
TOPIC_PREFIX="s2d-topic-"
TOPIC_COUNT=2
SOURCE_BOOTSTRAP="source-kafka.${NAMESPACE}.svc.cluster.local:9071"
DEST_BOOTSTRAP="destination-kafka.${NAMESPACE}.svc.cluster.local:9071"
REST_ENDPOINT="http://destination-kafka.${NAMESPACE}.svc.cluster.local:8090"
RUNNER="s2d-runner"
SEED_RECORDS=300
MIN_PARTITION_RECORDS=10

# topic_name — zero-padded topic name for an index (1 -> s2d-topic-001).
topic_name() { printf '%s%03d' "${TOPIC_PREFIX}" "$1"; }
# partitions_of — s2d-topic-001 has 3 partitions, s2d-topic-002 one.
partitions_of() { case "$1" in 1) echo 3 ;; *) echo 1 ;; esac; }

k() { kubectl --context "${PROFILE}" -n "${NAMESPACE}" "$@"; }

# rest METHOD URL [BODY] — one destination REST call, made from the runner pod
# (the REST endpoint is in-cluster). The credential comes from the pod's own env,
# so it never appears on this exec argv.
rest() {
  k exec "${RUNNER}" -- sh -c \
    'curl -sS -f -u "${KCP_S2D_DEST_SASL_USER}:${KCP_S2D_DEST_SASL_PASSWORD}" -X "$1" -H "Content-Type: application/json" ${3:+--data "$3"} "$2"' \
    _ "$@"
}

TOPICS=()
for i in $(seq 1 "${TOPIC_COUNT}"); do TOPICS+=("$(topic_name "$i")"); done

echo "=== KCP static-to-dynamic E2E setup ==="
echo "Gateway mode:   ${GATEWAY_MODE} (hotReload.enabled=${HOT_RELOAD_ENABLED})"
echo "Profile:        ${PROFILE}"
echo "CFK chart:      ${CFK_CHART_VERSION} (${CFK_CHART_REPO})"
echo "Gateway image:  ${GATEWAY_IMAGE} (static route on the source, clients through it)"
echo "Source topics:  ${TOPICS[*]}"
echo ""

# --- Preflight, minikube, images, operator, credentials, clusters (shared) ---
e2e_preflight
e2e_start_minikube
e2e_pull_images
e2e_install_operator
e2e_create_credentials
e2e_deploy_kafka

# --- Secrets: licence, gateway client-tls, runner REST creds (shared) ---
e2e_install_licence
e2e_create_client_tls
e2e_create_rest_credentials_secret

# --- Source topics ---
echo "Creating ${TOPIC_COUNT} topics on the source..."
for i in $(seq 1 "${TOPIC_COUNT}"); do
  k apply -f - >/dev/null <<EOF
apiVersion: platform.confluent.io/v1beta1
kind: KafkaTopic
metadata:
  name: $(topic_name "$i")
  namespace: ${NAMESPACE}
spec:
  replicas: 1
  partitionCount: $(partitions_of "$i")
  configs:
    cleanup.policy: delete
  kafkaClusterRef:
    name: source-kafka
EOF
done
echo "Waiting for source topics to reach CREATED..."
for t in "${TOPICS[@]}"; do
  created=""
  for _ in $(seq 1 60); do
    if k get kafkatopic "${t}" -o jsonpath='{.status.state}' 2>/dev/null | grep -q CREATED; then created=1; break; fi
    sleep 3
  done
  [ -n "${created}" ] || { echo "FATAL: topic ${t} never reached CREATED" >&2; exit 1; }
done
echo "  OK: source topics created"

# --- KafkaRestClass (shared) + cluster link with no mirrors ---
e2e_apply_rest_class
# consumer.offset.sync.enable must be off: the conversion refuses a link that
# syncs offsets itself. No mirror topics: the baseline test creates the one its
# dynamicMigration dry run needs.
echo "Creating cluster link ${CLUSTER_LINK_NAME} (no mirrors, consumer.offset.sync.enable=false)..."
LINK_CR="${RENDERED_DIR}/cluster-link.yaml"
mkdir -p "${RENDERED_DIR}"
cat > "${LINK_CR}" <<EOF
apiVersion: platform.confluent.io/v1beta1
kind: ClusterLink
metadata:
  name: ${CLUSTER_LINK_NAME}
  namespace: ${NAMESPACE}
spec:
  sourceKafkaCluster:
    kafkaRestClassRef:
      name: source-kafka-rest-class
    bootstrapEndpoint: ${SOURCE_BOOTSTRAP}
  destinationKafkaCluster:
    kafkaRestClassRef:
      name: destination-kafka-rest-class
  configs:
    consumer.offset.sync.enable: "false"
EOF
k apply -f "${LINK_CR}"
linked=""
for _ in $(seq 1 60); do
  if k get clusterlink "${CLUSTER_LINK_NAME}" -o jsonpath='{.status.state}' 2>/dev/null | grep -q CREATED; then linked=1; break; fi
  sleep 5
done
[ -n "${linked}" ] || { echo "FATAL: cluster link ${CLUSTER_LINK_NAME} never reached CREATED" >&2; exit 1; }
echo "  OK: cluster link created"

# --- Discover the destination cluster ID ---
DEST_CLUSTER_ID="$(k get kafka destination-kafka -o jsonpath='{.status.clusterID}' 2>/dev/null || echo '')"
[ -n "${DEST_CLUSTER_ID}" ] || { echo "FATAL: could not read destination cluster ID"; exit 1; }

# --- Gateway (static on the source, swap auth staged for the destination) ---
e2e_stage_swap_auth_secrets
echo "Rendering + applying the gateway CR (route static on the source)..."
GATEWAY_CR="${RENDERED_DIR}/gateway-static-to-dynamic.yaml"
sed -e "s/__GATEWAY_NAME__/${GATEWAY_NAME}/g" \
    -e "s/__REPLICAS__/${GATEWAY_REPLICAS}/g" \
    -e "s|__GATEWAY_IMAGE__|${GATEWAY_IMAGE}|g" \
    -e "s|__INIT_IMAGE__|${INIT_IMAGE}|g" \
    -e "s/__ROUTE_NAME__/${ROUTE_NAME}/g" \
    -e "s|__SOURCE_BOOTSTRAP__|${SOURCE_BOOTSTRAP}|g" \
    -e "s|__DEST_BOOTSTRAP__|${DEST_BOOTSTRAP}|g" \
    -e "s/__HOT_RELOAD_ENABLED__/${HOT_RELOAD_ENABLED}/g" \
    "${TEMPLATES_DIR}/gateway-static-to-dynamic.yaml" > "${GATEWAY_CR}"
k apply -f "${GATEWAY_CR}"
echo "Waiting for ${GATEWAY_REPLICAS} gateway pod(s) to be Ready..."
wait_for_pods "app=${GATEWAY_NAME}"
# Without an Enterprise licence the config-file watcher never starts and every
# hot reload is silently dropped. Not needed when hot reload is off: nothing
# hot-reloads.
echo "Checking the gateway accepted the licence..."
if [ "${HOT_RELOAD_ENABLED}" != "true" ]; then
  echo "  - hot reload is off in ${GATEWAY_MODE} mode, skipping the hot-reload licence check"
elif k logs -l "app=${GATEWAY_NAME}" --tail=-1 2>/dev/null | grep -qi "Hot-reload feature is not enabled"; then
  echo "FATAL: gateway reports 'Hot-reload feature is not enabled' — licence not accepted as Enterprise." >&2
  exit 1
else
  echo "  OK: no trial-mode hot-reload warning in gateway logs"
fi

# --- Client truststore: trust the gateway's self-signed client-tls certificate ---
echo "Building the client truststore from the gateway keystore..."
TRUST_DIR="$(mktemp -d)"
k get secret client-tls -o 'jsonpath={.data.keystore\.jks}' | base64 -d > "${TRUST_DIR}/keystore.jks"
keytool -exportcert -alias gateway -keystore "${TRUST_DIR}/keystore.jks" -storepass changeit \
  -rfc -file "${TRUST_DIR}/gateway.pem" >/dev/null 2>&1
keytool -importcert -noprompt -alias gateway -file "${TRUST_DIR}/gateway.pem" \
  -keystore "${TRUST_DIR}/truststore.jks" -storepass changeit -storetype JKS >/dev/null 2>&1
apply_secret s2d-gw-truststore --from-file=truststore.jks="${TRUST_DIR}/truststore.jks"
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
sed -e "s/__GATEWAY_IP__/${GATEWAY_IP}/g" "${TEMPLATES_DIR}/s2d-runner.yaml" > "${STATE_DIR}/s2d-runner.yaml"
kubectl --context "${PROFILE}" apply -f "${STATE_DIR}/s2d-runner.yaml"
wait_for_pods "app=${RUNNER}"
for tool in python3 curl kafka-console-producer kafka-get-offsets kafka-topics kafka-verifiable-producer kafka-verifiable-consumer; do
  k exec "${RUNNER}" -- sh -c "command -v ${tool}" >/dev/null 2>&1 || {
    echo "FATAL: ${tool} is not on the PATH of the ${RUNNER} image (cp-server:${CP_SERVER_TAG})" >&2; exit 1; }
done
echo "  OK: ${RUNNER} has python3, curl and the Kafka client tools"

# --- Records on every topic ---
# Keyed records spread over every partition (murmur2 of k0..k299 is fixed, so the
# spread is the same on every run); the minimum per partition is checked below.
echo "Writing ${SEED_RECORDS} records to each topic on the source..."
for t in "${TOPICS[@]}"; do
  seq 0 $((SEED_RECORDS - 1)) | awk '{print "k" $1 ":v" $1}' \
    | k exec -i "${RUNNER}" -- kafka-console-producer --bootstrap-server "${SOURCE_BOOTSTRAP}" \
        --topic "${t}" --property parse.key=true --property key.separator=: >/dev/null
done
for t in "${TOPICS[@]}"; do
  offsets="$(k exec "${RUNNER}" -- kafka-get-offsets --bootstrap-server "${SOURCE_BOOTSTRAP}" --topic "${t}" 2>/dev/null)"
  echo "${offsets}" | awk -F: -v min="${MIN_PARTITION_RECORDS}" -v t="${t}" '
    NF == 3 { n++; if ($3 < min) { print "FATAL: " t " partition " $2 " has only " $3 " records" > "/dev/stderr"; bad = 1 } }
    END { if (n == 0) { print "FATAL: no offsets read for " t > "/dev/stderr"; bad = 1 } exit bad }'
done
echo "  OK: every topic partition holds at least ${MIN_PARTITION_RECORDS} records"

# --- Block CFK reconcile on the link once it answers over REST ---
# The tests create a mirror and flip consumer.offset.sync.enable over REST; a
# reconcile would put the CR's configs back under them.
link_url="${REST_ENDPOINT}/kafka/v3/clusters/${DEST_CLUSTER_ID}/links/${CLUSTER_LINK_NAME}"
echo "Waiting for the cluster link to answer over REST..."
seen=""
for _ in $(seq 1 60); do
  if rest GET "${link_url}" >/dev/null 2>&1; then seen=1; break; fi
  sleep 5
done
[ -n "${seen}" ] || { echo "FATAL: cluster link ${CLUSTER_LINK_NAME} is not visible over REST" >&2; exit 1; }
rest GET "${link_url}/configs/consumer.offset.sync.enable" | grep -q '"value": *"false"' || {
  echo "FATAL: consumer.offset.sync.enable is not false on ${CLUSTER_LINK_NAME}" >&2; exit 1; }
echo "Blocking CFK reconciliation on the cluster link..."
k annotate clusterlink "${CLUSTER_LINK_NAME}" platform.confluent.io/block-reconcile=true --overwrite

# --- Prove clients can talk through the gateway (metadata call) ---
echo "Listing topics through the gateway (${GATEWAY_BOOTSTRAP})..."
k exec "${RUNNER}" -- sh -c 'printf "security.protocol=SSL\nssl.truststore.location=/etc/s2d-gw-trust/truststore.jks\nssl.truststore.password=changeit\n" > /workspace/gw-client.properties'
listed="$(k exec "${RUNNER}" -- kafka-topics --bootstrap-server "${GATEWAY_BOOTSTRAP}" \
  --command-config /workspace/gw-client.properties --list 2>/dev/null || true)"
echo "${listed}" | grep -qx "$(topic_name 1)" || {
  echo "FATAL: a metadata call through the gateway did not list $(topic_name 1); got:" >&2
  echo "${listed}" >&2
  exit 1; }
echo "  OK: metadata through the gateway lists the source topics"

# Credentials are files, not inline blocks; run.sh copies them into the runner.
printf 'unauthenticated_plaintext: {}\n' > "${RENDERED_DIR}/source-creds.yaml"
printf 'sasl_plain:\n  username: "%s"\n  password: "%s"\n  tls: true\ninsecure_skip_tls_verify: true\n' \
  "${DEST_SASL_USER}" "${DEST_SASL_PASSWORD}" > "${RENDERED_DIR}/dest-kafka-creds.yaml"
printf 'api_key: "%s"\napi_secret: "%s"\n' \
  "${DEST_SASL_USER}" "${DEST_SASL_PASSWORD}" > "${RENDERED_DIR}/link-creds.yaml"
chmod 600 "${RENDERED_DIR}"/*-creds.yaml

# --- Write .env (no secrets: the SASL password lives only in the k8s Secret) ---
{
  echo "# Generated by setup.sh - do not edit. Contains no secrets."
  echo "KCP_S2D_KUBE_CONTEXT=${PROFILE}"
  echo "KCP_S2D_GATEWAY_MODE=${GATEWAY_MODE}"
  echo "KCP_S2D_NAMESPACE=${NAMESPACE}"
  echo "KCP_S2D_RUNNER_POD=${RUNNER}"
  echo "KCP_S2D_GATEWAY_NAME=${GATEWAY_NAME}"
  echo "KCP_S2D_ROUTE_NAME=${ROUTE_NAME}"
  echo "KCP_S2D_SOURCE_DOMAIN=${SOURCE_DOMAIN}"
  echo "KCP_S2D_SOURCE_BOOTSTRAP_ID=${SOURCE_BOOTSTRAP_ID}"
  echo "KCP_S2D_DEST_DOMAIN=${DEST_DOMAIN}"
  echo "KCP_S2D_DEST_BOOTSTRAP_ID=${DEST_BOOTSTRAP_ID}"
  echo "KCP_S2D_SOURCE_BOOTSTRAP=${SOURCE_BOOTSTRAP}"
  echo "KCP_S2D_DEST_BOOTSTRAP=${DEST_BOOTSTRAP}"
  echo "KCP_S2D_GATEWAY_BOOTSTRAP=${GATEWAY_BOOTSTRAP}"
  echo "KCP_S2D_REST_ENDPOINT=${REST_ENDPOINT}"
  echo "KCP_S2D_DEST_CLUSTER_ID=${DEST_CLUSTER_ID}"
  echo "KCP_S2D_CLUSTER_LINK_NAME=${CLUSTER_LINK_NAME}"
  echo "KCP_S2D_TOPIC_PREFIX=${TOPIC_PREFIX}"
} > "${ENV_FILE}"

echo ""
echo "=== Setup complete ==="
echo "Environment written to ${ENV_FILE}"
echo "Dest cluster ID: ${DEST_CLUSTER_ID}"
k get pods
echo ""
echo "Run tests with: GATEWAY_MODE=${GATEWAY_MODE} make test-static-to-dynamic-run"
