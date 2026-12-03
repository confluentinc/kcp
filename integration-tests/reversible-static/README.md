# Reversible static migration — live E2E

Proves `spec.reversibleStaticMigration` end to end against a **live Confluent
Gateway** (static route, hot reload), a real bidirectional cluster link and
real clients (Minikube profile `kcp-e2e-reversible-static`): every selected
topic is reversed onto the side named by `writableOn` behind kcp's fence, the
route is switched there, and a flip back (only `writableOn` changes) reverses
them home again.

Each test drives the real `kcp migration cutover execute`, optionally stopping
it with the killpoint seams (`KCP_TEST_CANCEL_AFTER=<state>` for an abrupt exit
after a state or at `reverse_accepted`, `KCP_TEST_FAIL_AT=<event>` for a step
failure, `KCP_TEST_HOLD_AFTER=<state>` with `KCP_TEST_HOLD_FILE=<file>` to hold
a run), inspects the live world it leaves (the gateway CR, both copies' mirror
rows, offsets on both clusters), and re-runs the same manifest. The binary
runs **inside the cluster** in the `rs-runner` pod (image `cp-server`);
`run.sh` compiles the suite and a linux `kcp`, streams them and the rendered
credential files in with `kubectl exec -i ... cat` (the image has no `tar`),
and runs the suite there.

## The environment

`setup.sh` stands up:

- A source CP Kafka (PLAINTEXT) and a destination CP Kafka (SASL_SSL), each
  with its REST API reachable from the runner: the source's unauthenticated,
  the destination's with basic auth.
- `rs-topic-001` to `rs-topic-004` on the source (`001` has 3 partitions),
  300 records each.
- The link `rs-link`, created on both clusters with `link.mode=BIDIRECTIONAL`,
  `consumer.offset.sync.enable=true`, `consumer.offset.sync.ms=5000` and the
  single `*` `LOCAL_MIRROR` group filter. The destination copy reaches the
  source's PLAINTEXT listener; the source copy reaches the destination's
  SASL_SSL listener with the destination credential.
- The four topics mirrored on the destination, ACTIVE. The source copy has no
  rows until the first reversal.
- The gateway `rs-gateway` (2 replicas, hot reload) with the static route
  `rs-route` bound to `source-domain`, swap auth staged for `source-domain` and
  `destination-domain`. Clients connect over TLS; the gateway swaps the
  anonymous client for `testuser` on both clusters.
- The `rs-runner` pod.

The source broker is this suite's own manifest
(`testdata/manifests/source-kafka.yaml`), passed to the shared
`e2e_deploy_kafka` through `E2E_SOURCE_KAFKA_MANIFEST`. It adds what the
shared source lacks: the cluster-link metadata topic at replication factor 1,
a `password.encoder.secret` for the destination credential its copy of the
link stores, and a SASL/PLAIN listener on 9204 for the gateway's swap auth.
kcp and the link use the PLAINTEXT listener. The other shared steps (version
pins, minikube, images, operator, licence, client-tls, REST credential,
swap-auth secrets) come from `../lib/cp-e2e-env.sh`.

Every test starts with a reset: any topic left writable on the destination is
reversed back on the source copy and the rows settle, the route is put back
static on `source-domain` and unfenced (fresh `configId`, hot-reloaded on
every pod), and every consumer group is deleted on both clusters.

## The tests

| File | Tests |
|---|---|
| `baseline_e2e_test.go` | `TestReversible_Baseline`: dry run, a flip to the destination, a re-run that is nothing to do, a flip back by changing `writableOn`; seeded offsets follow each flip |
| `resume_e2e_test.go` | `TestResume_After*`: run 1 interrupted after each state (and at `reverse_accepted`), the world it leaves checked, and a plain re-run finishing with the baseline's end state. `TestReversible_Batched`: `--reverse-batch-size 2`, two batches each way. `TestResume_MidBatch`: a re-run after the first batch sends only the second; `TestResume_MidBatchFailAtVerifyFenceKeepsFence`: a failure on that re-run keeps the fence, as reconcile forbids the rollback |
| `rollback_e2e_test.go` | Before the line, a failure at `verify_fence`, at `reverse` before anything is submitted, or at `fence` on a re-run after an interrupted fence removes the fence. Past the line, a failure at `await_settled` or `switch` keeps it. A plain re-run finishes each |
| `backout_e2e_test.go` | `TestBackOut_AfterSettled`: a flip stopped at `settled`, then `writableOn` set back to the source, reverses every topic home and unfences onto the source with no rollback. `TestBackOut_RightAfterReverseAccepted`: with a consumer reading through the gateway, a back-out sent right after `reverse_accepted` is refused with the fence kept: every topic still reversing is named as mid-reversal (reconcile refuses it rather than waiting), or the group is still a member on the source. The fence cuts the consumer's heartbeats, so its membership there lasts one session timeout from the fence; the test kills the consumer so it cannot rejoin once a later run unfences. Once both clear, a re-run backs out. `TestBackOut_FailureKeepsFence`: a back-out failing at `verify_fence` keeps the fence |
| `held_e2e_test.go` | Runs held with `KCP_TEST_HOLD_AFTER`. `TestHeld_GroupJoinsEnteredSideRefusesVerify`: a consumer joining an in-scope group directly on the destination while the run is held after `fenced` makes `verify_fence` refuse and roll back. `TestHeld_CRChangedBeforeReverseStopsWithNoWrite`: a `spec.configId` change while held after `fence_verified` stops the run with no gateway write |

The route inspection (`route.go`) is untagged and unit-tested by `make test-go`.

## Tangible evidence

`run.sh` saves every run to `.reports/<date>-<time>/` (gitignored), whether
the tests pass or fail:

```
.reports/2026-12-03-101500/
├── run.log
└── TestReversible_Baseline/
    ├── rs-baseline.yaml              <- each manifest a test ran
    ├── before.md                     <- route, both copies' rows, offsets
    ├── kcp-run-1-dry-run.log         <- kcp's raw output, per run
    ├── kcp-run-2-execute.log
    ├── after-forward.md
    ├── ...
    ├── after.md
    └── test.log
```

## Running

Needs the CP Enterprise licence: `GATEWAY_LICENSE_KEY`, a GCP secret named by
`GATEWAY_LICENSE_GCP_SECRET`, or AWS credentials for Secrets Manager
`kcp/e2e/gateway-license` (locally, run `sso` first).

```bash
make test-reversible-static-setup                              # once (minutes)
make test-reversible-static-run RUN=TestReversible_Baseline    # one test, or omit RUN for all
make test-reversible-static-teardown
```

CI runs it as the Semaphore block `integration: reversible-static e2e`. The
env vars are named `KCP_RS_*`; the destination credential reaches the pod only
through the `tbm-rest-credentials` Secret, never a `kubectl exec` argv. A
Kafka CLI client the tests run directly against the destination reads it from
the pod env through Kafka's `EnvVarConfigProvider`, so it is not on the
client's argv or in its properties file either.
