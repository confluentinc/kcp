# Reversible static migration — live E2E

Proves `spec.reversibleStaticMigration` end to end against a **live Confluent
Gateway** (static route, hot reload), a real bidirectional cluster link and
real clients (Minikube profile `kcp-e2e-reversible-static`). Every selected
topic is reversed onto the side named by `writableOn` behind kcp's fence, and
the route is switched there. A flip back, where only `writableOn` changes,
reverses them home again.

Each test drives the real `kcp migration cutover execute`, optionally stopping
it with the killpoint seams:

- `KCP_TEST_CANCEL_AFTER=<state>` for an abrupt exit after a state, or at the
  `reverse_accepted` checkpoint.
- `KCP_TEST_FAIL_AT=<event>` for a step failure.
- `KCP_TEST_HOLD_AFTER=<state>` with `KCP_TEST_HOLD_FILE=<file>` to hold a run:
  kcp creates `<file>.held` on reaching the state and waits until `<file>`
  exists, so the test can change the world while the run is paused.

It then inspects the live world the run leaves (the gateway CR, both copies'
mirror rows, offsets on both clusters) and re-runs the same manifest. The
binary runs **inside the cluster** in the `rs-runner` pod (image `cp-server`,
so the Kafka CLI tools, `kafka-verifiable-producer` and
`kafka-verifiable-consumer` are on its PATH). `run.sh` compiles the suite and a
linux `kcp`, streams them and the rendered credential files in with
`kubectl exec -i ... cat` (the image has no `tar`, so `kubectl cp` cannot be
used), stops any Kafka client an interrupted earlier run left in the pod, and
runs the suite there.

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
| `resume_e2e_test.go` | `TestResume_After{Initialized,LagsOK,Fenced,FenceVerified,ReverseAccepted,Reversed,Settled,Switched}`: run 1 interrupted after each state (and at `reverse_accepted`), the world it leaves checked, and a plain re-run finishing with the baseline's end state. `TestReversible_Batched`: `--reverse-batch-size 2`, two batches each way, the second sent once the first settled. `TestResume_MidBatch`: a re-run after the first batch confirms it settled, then sends only the second. `TestResume_MidBatchFailAtVerifyFenceKeepsFence`: a failure on that re-run keeps the fence, as reconcile forbids the rollback |
| `rollback_e2e_test.go` | Before the line: `TestRollback_FailAtVerifyFence`, `TestRollback_FailAtReverseBeforeSubmit` (nothing submitted) and `TestRollback_FailAtFenceOnRerunRemovesEarlierFence` remove the fence. Past the line: `TestPastLine_FailAtSettleKeepsFence` and `TestPastLine_FailAtSwitchKeepsFence` keep it. A plain re-run finishes each |
| `backout_e2e_test.go` | `TestBackOut_AfterSettled`: a flip stopped at `settled`, then `writableOn` set back to the source, reverses every topic home and unfences onto the source with no rollback. `TestBackOut_RightAfterReverseAccepted`: with a consumer reading through the gateway, a back-out sent right after `reverse_accepted` is refused with the fence kept: every topic still reversing is named as mid-reversal (reconcile refuses it rather than waiting), or the group is still a member on the source. The fence cuts the consumer's heartbeats, so its membership there lasts one session timeout from the fence; the test kills the consumer so it cannot rejoin once a later run unfences. Once both clear, a re-run backs out. `TestBackOut_FailureKeepsFence`: a back-out failing at `verify_fence` keeps the fence |
| `held_e2e_test.go` | `TestHeld_GroupJoinsEnteredSideRefusesVerify`: a consumer joining an in-scope group directly on the destination while the run is held after `fenced` makes `verify_fence` refuse and roll back. `TestHeld_CRChangedBeforeReverseStopsWithNoWrite`: a `spec.configId` change while held after `fence_verified` stops the run with no gateway write |
| `continuous_e2e_test.go` | `TestContinuousClients_RoundTrip`: a producer per link topic and a group of 2 consumers on `rs-topic-001`, all through the gateway, across a flip to the destination and a flip back |

`TestContinuousClients_RoundTrip` starts one `kafka-verifiable-producer` per
link topic (idempotent, `acks=all`, 20 records/s each) and a group of two
`kafka-verifiable-consumer`s on `rs-topic-001`, all through the gateway. The
clients run 10 s, then the route flips to the destination; they run 30 s past
the switch, the route flips back, and they run 30 s more before the producers
stop and the consumers drain. After each flip it asserts:

- **Coordination moved.** The group is Stable on the side entered with both
  members, Empty on the side left, and its offsets on the side entered
  advance.
- **Traffic after each switch.** Every producer has records acknowledged
  between the first switch and the second fence, and after the second switch,
  with no send error at all.
- **No missed record.** Every acknowledged value on `rs-topic-001` is read at
  least once by the group.

The checker runs once per flip. Each run classifies re-reads around that
flip's fence onset and switch, as a CR watcher saw them every 500 ms:
fence-onset (first read within [onset-10s, onset+15s]), switch (first read no
earlier than 5s before the switch, re-read within 60s after it) or
unexplained. A summary line then gives each re-read to the latest flip whose
fence window had opened by its first read, classified by that flip's windows,
so one flip's re-reads do not read as unexplained under the other's. Re-reads are counted in `checker.txt` and never fail a check:
the guarantee under test is at-least-once. The checker is route-conversion's
untagged `checker.go`, imported rather than copied.

Every kcp run in this test passes `--lag-threshold 1000`. The lag wait before
the fence reads the sampled `mirror_lags` on the copy being reversed, and
under steady writes those samples may never read 0 on every partition at
once, so the default threshold of 0 could wait forever. A threshold of 1000
lets the fence go up while the clients write; the reversal then drains every
mirror to 0 behind the fence anyway, so no record is lost.

`checker.txt` also records each flip's fence duration. It is taken from the
run's own `kcp.log`, from the first `Fenced gateway CR applied` line to the
`Route switched to ... and fence removed` line. The console output carries no
timestamps, so each kcp run in this test gets a fresh working directory, and
its `kcp.log` holds that run only. `kcp.log` timestamps are whole seconds; the
watcher's millisecond fence-to-switch time is printed beside it.

The route inspection (`route.go`) is untagged and unit-tested by
`make test-go`.

## Tangible evidence

`run.sh` saves every run to `.reports/<date>-<time>/` (gitignored), whether
the tests pass or fail:

```
.reports/2026-12-03-101500/
├── run.log
├── TestReversible_Baseline/
│   ├── rs-baseline.yaml              <- each manifest a test ran
│   ├── before.md                     <- route, both copies' rows, offsets
│   ├── kcp-run-1-dry-run.log         <- kcp's raw output, per run
│   ├── kcp-run-2-execute.log
│   ├── after-forward.md
│   ├── ...
│   ├── after.md
│   └── test.log                      <- the test's slice of run.log
└── TestContinuousClients_RoundTrip/
    ├── kcp-run-forward.log / .kcp.log  <- kcp's output and its kcp.log, per flip
    ├── kcp-run-back.log / .kcp.log
    ├── consumer-rs-continuous-a.log/.err   <- the clients' JSON lines and log4j output
    ├── producer-rs-topic-001.log/.err
    ├── checker.txt                   <- fence durations and the verdicts
    └── ...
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

`make test-reversible-static` does all three, tearing down even on failure.
The whole suite takes about 20 minutes after setup; the continuous-client
test is about 3 of them. CI runs it as the Semaphore block
`integration: reversible-static e2e`.

The env vars are named `KCP_RS_*`; the destination credential reaches the pod
only through the `tbm-rest-credentials` Secret, never a `kubectl exec` argv. A
Kafka CLI client the tests run directly against the destination reads it from
the pod env through Kafka's `EnvVarConfigProvider`, so it is not on the
client's argv or in its properties file either. The clients that go through
the gateway carry no credential: the gateway swaps in each cluster's own.
