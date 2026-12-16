# Static-to-dynamic route conversion (s2d): live E2E

Proves `spec.staticToDynamicConversion` end to end against a **live Confluent
Gateway**, a real cluster link and real clients: a static route bound to the
source domain is converted to kcp's starting dynamic route (both domains bound,
every topic still routed to the source, group coordination on the source), so a
topic-based migration (`dynamicMigration`) can start from it.

The suite runs in two gateway modes, each on its own Minikube profile
(`kcp-e2e-s2d-<mode>`), selected by `GATEWAY_MODE`:

- `hot-reload` (the default): `spec.hotReload.enabled: true`.
- `rollout`: `spec.hotReload.enabled: false`.

The conversion rolls the gateway pods in both modes: once the route binds the
destination, CFK mounts the destination's swap-auth secret, which changes the
pod template. The two modes prove kcp confirms the change through the roll path
whether hot reload is on or off.

Each test drives the real `kcp migration cutover execute` and inspects the live
world it leaves (gateway CR, offsets on both clusters, destination high-water
marks). The binary runs **inside the cluster** in the `s2d-runner` pod (image
`cp-server`, so `kafka-verifiable-producer` and `kafka-verifiable-consumer` are
on its PATH); `run.sh` compiles the suite and a linux `kcp`, streams them, the
rendered gateway CR and the credential files in with `kubectl exec -i ... cat`
(the image has no `tar`), and runs the suite there.

## The environment

`setup.sh` stands up a source CP Kafka (PLAINTEXT) and a destination CP Kafka
(SASL_SSL), the cluster link `s2d-link` with
`consumer.offset.sync.enable=false` and no mirrors (CFK reconcile on it is then
blocked, so the tests can change it over REST), `s2d-topic-001` (3 partitions)
and `s2d-topic-002` on the source with 300 records each, and the gateway
`s2d-gateway` (2 replicas) whose route `s2d-route` clients really use: the host
(SNI) strategy with TLS to the gateway, static on the source domain, with
passthrough to the source and swap auth to the destination already staged on it.

The setup steps shared with the other CP e2e suites live in
`../lib/cp-e2e-env.sh`, and the cluster manifests are idempotent-fsm's
(`../idempotent-fsm/testdata/manifests`).

Every test starts with a reset: the route back to the starting route from the
rendered gateway CR (rewritten with a fresh `configId` and confirmed on every
pod when the live route differs; left alone when it already matches, since a
`configId`-only change may never reach a gateway with hot reload off), the
gateway settled (rollout complete, every pod Ready), the link's
offset sync off, every suite topic deleted from the destination, and every
consumer group deleted on both clusters.

## The tests

| File | Tests |
|---|---|
| `baseline_e2e_test.go` | `TestConversion_Baseline`: the dry run is feasible, runs the staged auth Secret check rather than skipping it, and writes nothing, execute converts to the canonical dynamic route, a `dynamicMigration` dry run on it passes every check, a re-run is nothing to do |
| `refusal_e2e_test.go` | `TestRefusal_{TargetBound,MissingStagedAuth,MissingStagedSecret,FenceOnRoute,OffsetSyncOn,DynamicNotCanonical,PortStrategy}`: each refuses by its named precondition with the gateway CR spec unchanged |
| `rollback_e2e_test.go` | `TestRollback_UnconfirmedConvertRestoresStaticRoute`: with short gateway timeouts (rollout mode 1s/1s; hot-reload mode rolloutTimeout 10s so the hot-reload smoke test still passes) the dynamic route lands unconfirmed, kcp restores the static route, and a plain re-run converts |
| `continuous_e2e_test.go` | `TestContinuousClients_Conversion`: a 2-member classic group and a producer through the gateway across the conversion; no acknowledged record missed, nothing on the destination, offsets on the source only |

`route.go` (untagged, unit-tested by `make test-go`) holds the route shapes and
checks the live assertions rely on.

## Running it

```bash
# One mode, set up, run and torn down (needs a CP Enterprise licence + AWS creds):
AWS_PROFILE=<profile> AWS_REGION=us-east-1 GATEWAY_MODE=hot-reload make test-static-to-dynamic
AWS_PROFILE=<profile> AWS_REGION=us-east-1 GATEWAY_MODE=rollout make test-static-to-dynamic

# Or step by step, keeping the cluster between runs:
GATEWAY_MODE=rollout make test-static-to-dynamic-setup
GATEWAY_MODE=rollout make test-static-to-dynamic-run RUN=TestRefusal
GATEWAY_MODE=rollout make test-static-to-dynamic-teardown
```

Each run is saved to `.reports/<mode>/<date>-<time>/` (gitignored): `run.log`
is the whole run, and each test gets a folder with the manifests it ran, kcp's
raw output per run, the client logs and delivery verdict for the client test,
and `test.log` (its slice of `run.log`).
