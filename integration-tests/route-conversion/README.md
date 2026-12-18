# Route conversion (d2s) — live E2E

Proves `spec.dynamicToStaticConversion` end to end against a **live Confluent
Gateway** (dynamic route, hot reload), a real cluster link and real clients
(Minikube profile `kcp-e2e-route-conversion`): a dynamic route left by a
finished topic-based migration is converted to a static route on the
destination, with the consumer groups' committed offsets copied across.

Each test drives the real `kcp migration cutover execute`, optionally stopping it with
the killpoint seams (`KCP_TEST_CANCEL_AFTER=<state>` for an abrupt exit after
a state, `KCP_TEST_FAIL_AT=<event>` for a step failure), inspects the live
world it leaves (gateway CR, mirror states, offsets on both clusters), and
re-runs the same manifest. The binary runs **inside the cluster** in the
`rc-runner` pod (image `cp-server`, so `kafka-verifiable-producer` and
`kafka-verifiable-consumer` are on its PATH); `run.sh` compiles the suite and
a linux `kcp`, streams them and the rendered credential files in with
`kubectl exec -i ... cat` (the image has no `tar`, so `kubectl cp` cannot be
used), and runs the suite there.

## The environment

`setup.sh` stands up a source CP Kafka (PLAINTEXT) and a destination CP Kafka
(SASL_SSL), the cluster link `rc-link` mirroring `rc-topic-001`…`006`
(`001` and `002` have 3 partitions) with `consumer.offset.sync.enable=false`,
`rc-orphan` on the source only, and the gateway `rc-gateway` (2 replicas)
whose route `rc-route` clients really use: TLS to the gateway, swap auth from
the gateway to the destination. It writes 300 records to every link topic,
promotes every mirror, and leaves the route in its post-TBM shape (every link
topic routed to the destination, coordination on the source, no fence).

The setup steps shared with `integration-tests/idempotent-fsm` (version pins,
minikube, images, operator, clusters, licence, client-tls, REST credential,
REST class, swap-auth secrets) live in `../lib/cp-e2e-env.sh`, and the cluster
manifests are idempotent-fsm's (`../idempotent-fsm/testdata/manifests`).

Every test starts with a reset: every link mirror promoted (including one an
earlier test added), the route back in its post-TBM shape over every link
topic (fresh `configId`, hot-reloaded on every pod), and every consumer group
deleted on both clusters.

## The tests

| File | Tests |
|---|---|
| `baseline_e2e_test.go` | `TestConversion_Baseline`: dry run, execute, offsets copied with metadata and leader epoch -1, re-run is nothing to do |
| `resume_e2e_test.go` | `TestResume_After{Initialized,Fenced,FenceVerified,OffsetsSynced,Switched}`: interrupted after each state, then resumed |
| `rollback_e2e_test.go` | failures at `verify_fence`, `sync_offsets` and `switch`, and at `fence` on a re-run after an interrupted fence |
| `refusal_e2e_test.go` | an unpromoted link topic, a group committing outside the link, a group live on the destination (classic and KIP-848), a destination member joining during the window, a direct commit during the window, a refusal with kcp's fence already up |
| `continuous_e2e_test.go` | `TestContinuousClients_Conversion` and `TestContinuousClients_ResumeAfterOffsetsSynced`: producers and consumers through the gateway across the conversion |
| `generation_e2e_test.go` | `TestGeneration_CRChangedAfterFenceRefusesVerify` and `TestGeneration_CRChangedBeforeSyncOffsetsStopsWithNoWrite`: the gateway CR changes while a run is held, and kcp stops with no gateway write |
| `direct_e2e_test.go` | the route coordinating on the destination: `TestDirect_SwitchMovesNoGroup` (no fence, no offset copy, clients keep their membership) and `TestDirect_FailedSwitchLeavesDynamic` (the switch fails through `KCP_TEST_FAIL_AT=switch` before reaching the CR; the route is unchanged) |
| `drift_e2e_test.go` | `TestDrift_StalledSwitchRerunIsRefused`: the CR holds the static route the operator never observed, and a dry-run and a re-run refuse |

The generation and drift tests hold a run after a state with the hold seam
(`KCP_TEST_HOLD_AFTER=<state>`, with `KCP_TEST_HOLD_FILE=<file>`): kcp creates
`<file>.held` on reaching the state and waits until `<file>` exists, so the
test can change the world while the run is paused.

`TestGeneration_CRChangedAfterFenceRefusesVerify` holds the run after
`fenced`, changes the gateway CR's `spec.configId` (which moves
`metadata.generation`) and releases it. `verify_fence` reads the CR, finds a
generation kcp didn't write, and the run exits non-zero with `Stopping with no
gateway write — fence applied, not verified`. kcp's fence is still on the
route, no seeded group has offsets on the destination, and the CR's generation
is still the change's.

`TestGeneration_CRChangedBeforeSyncOffsetsStopsWithNoWrite` is the same with
the run held after `fence_verified`: the check before `sync_offsets` stops the
run with `Stopping with no gateway write — fence applied, offsets not synced`,
with the same end state.

`TestDrift_StalledSwitchRerunIsRefused` holds one run after `offsets_synced`
and stops the CFK operator while it is held (a new run could not be used: its
first gateway step runs the hot-reload smoke test, which waits for the
operator). On release the static route lands on the CR and the switch's wait
for the operator times out (`--rollout-timeout 45s --hot-reload-timeout 45s`),
so the run exits non-zero with the CR static and `status.observedGeneration`
behind `metadata.generation`. A `--dry-run` and a plain re-run then both
refuse with `the operator has not caught up with the CR`, and the CR's
generation doesn't move. The operator is scaled back up when the test ends,
through a cleanup registered before it is scaled down. This is the only test
that uses the runner's `deployments/scale` permission in `rc-runner.yaml`;
kcp never scales anything.

The continuous-client tests assert **coordination moved** (after the switch,
while the clients run, each group is Stable on the destination with all its
members, its source offsets no longer move, and its destination offsets are at
or past them and advance), **traffic after the switch** (each
group's producer has a record acknowledged after the route went static, and
no send error at all), **no missed record** (every acknowledged value read at
least once by each group). A value read more than once is classified as a
fence-onset re-read (first read within [onset-10s, onset+15s] of the fence
onset, its commit blocked), a switch re-read (first read no earlier than 5s
before the switch completed, re-read within 60s after it) or unexplained, and
the counts appear in `checker.txt`. Re-reads never fail a check: how many a
group makes depends on where its commit cycle falls against the fence, and the
guarantee under test is at-least-once. The checker (`../lib/checker.go`, shared
with the static-to-dynamic and migration-tbm suites) is a Go port of the manual
runs' `analyze.py`; it and the route inspection (`route.go`) are untagged and
unit-tested by `make test-go`.

## Tangible evidence

`run.sh` saves every run to `.reports/<date>-<time>/` (gitignored), whether
the tests pass or fail:

```
.reports/2026-10-09-101500/
├── run.log
└── TestContinuousClients_Conversion/
    ├── manifest.yaml
    ├── kcp-run-1-execute.log           ← kcp's raw output, per run
    ├── consumer-ct-manual-a.log/.err   ← the clients' JSON lines and log4j output
    ├── producer-rc-topic-001.log/.err
    ├── checker.txt                     ← the checker's verdict per group
    └── test.log
```

The other tests' folders hold `before.md` / `after*.md` (the route, every
mirror's state, the seeded groups' offsets on both clusters) and their kcp
logs.

## Running

Needs AWS credentials (ECR images and the CP Enterprise licence in AWS Secrets
Manager `kcp/e2e/gateway-license`) — locally, `assume` a nonprod-admin profile
first.

```bash
make test-route-conversion-setup                             # once (minutes)
make test-route-conversion-run RUN=TestConversion_Baseline   # one test, or omit RUN for all
make test-route-conversion-teardown
```

The whole suite takes about 20-25 minutes after setup. The environment uses about
5 GiB of Docker memory at rest (its profile is capped at 12 GiB) and can be up
alongside both idempotent-fsm environments if Docker has the memory. CI runs
it as the Semaphore block `integration: route-conversion e2e`.

The env vars are named `KCP_RC_*`; the destination credential reaches the pod
only through the `tbm-rest-credentials` Secret, never a `kubectl exec` argv.
