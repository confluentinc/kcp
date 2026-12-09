# Reversible static migration — live E2E

Proves `spec.reversibleStaticMigration` end to end against a live Confluent
Gateway (static route, hot reload), a real bidirectional cluster link and real
clients, on the Minikube profile `kcp-e2e-reversible-static`. Each test drives
the real `kcp migration cutover execute`, optionally stopping, failing or
holding it with the killpoint seams (`KCP_TEST_CANCEL_AFTER`,
`KCP_TEST_FAIL_AT`, `KCP_TEST_HOLD_AFTER`), then checks the world it leaves:
the gateway route, both copies' mirror rows and the groups' offsets.

## The environment

`setup.sh` stands up, with the shared steps from `../lib/cp-e2e-env.sh`:

- A source CP Kafka (PLAINTEXT, plus a SASL/PLAIN listener for the gateway's
  swap auth; `testdata/manifests/source-kafka.yaml`) and a destination CP Kafka
  (SASL_SSL), each with its REST API reachable from the runner.
- `rs-topic-001` to `rs-topic-004` on the source (`001` has 3 partitions),
  300 records each, mirrored ACTIVE on the destination.
- The link `rs-link` on both clusters (`testdata/create-link.py`):
  bidirectional, offset sync every 5 s with the single `*` `LOCAL_MIRROR`
  group filter.
- The gateway `rs-gateway` (2 replicas, hot reload) with the static route
  `rs-route` on `source-domain`, swap auth staged for both domains.
- The `rs-runner` pod (image `cp-server`) the tests run in. The destination
  credential reaches it only through the `tbm-rest-credentials` Secret.

Every test starts with a reset: every topic writable on the source again, the
route static on `source-domain` and unfenced, and no consumer group on either
cluster.

## Running

Needs the CP Enterprise licence: `GATEWAY_LICENSE_KEY`, a GCP secret named by
`GATEWAY_LICENSE_GCP_SECRET`, or AWS credentials for Secrets Manager
`kcp/e2e/gateway-license` (locally, run `sso` first).

```bash
make test-reversible-static-setup                              # once (minutes)
make test-reversible-static-run RUN=TestReversible_Baseline    # one test, or omit RUN for all
make test-reversible-static-teardown
```

`make test-reversible-static` does all three, tearing down even on failure. CI
runs it as the Semaphore block `integration: reversible-static e2e`. Each run is
saved to `.reports/<date>-<time>/` (gitignored), one folder per test with every
manifest, kcp's raw output per run and the client logs.

## The tests

| Test | What it proves |
|---|---|
| `TestReversible_Baseline` | A flip to the destination, a nothing-to-do re-run that leaves the CR generation unchanged, a flip back; offsets follow each flip |
| `TestResume_After/<stop>` | Interrupted after `lags_ok`, `fence_verified`, `reverse_accepted`, `settled` or `switched`, the run leaves the expected world and a re-run finishes |
| `TestFailAt/<step>` | A failure before the line (`verify_fence`, the fence step of a re-run) removes the fence; past it (`await_settled`, `switch`) keeps it; a re-run finishes |
| `TestReversible_Batched` | `--reverse-batch-size 2` sends two batches each way |
| `TestResume_MidBatch` | A re-run after the first batch sends only the second |
| `TestBackOut_AfterSettled` | `writableOn` set back after `settled` reverses every topic home |
| `TestBackOut_RightAfterReverseAccepted` | A back-out while the reversal is in flight is refused with the fence kept; once it settles it succeeds |
| `TestBackOut_FailureKeepsFence` | A back-out failing at `verify_fence` keeps the fence |
| `TestHeld_GroupJoinsEnteredSideRefusesVerify` | A group joining the destination while held after `fenced` makes `verify_fence` roll back |
| `TestHeld_CRChangedBeforeReverseStopsWithNoWrite` | A CR change while held after `fence_verified` stops the run with no gateway write |
| `TestContinuousClients_RoundTrip` | Producers and a consumer group through the gateway across a flip and back miss nothing and write after each switch, and the link ends as it started |
| `TestSyncPaused_Baseline` | With `consumerOffsetSync` declared, offsets committed while kcp holds sync paused (which only kcp can carry) land exactly on the side entered, each way; sync carries offsets again after the restore; both copies' link configs end as they started |
| `TestSyncPaused_FailAt/<step>` | A rollback (`verify_fence`, `copy_offsets`) also restores sync; a kept fence (`await_settled`, `switch`) leaves it paused for the re-run; a failed `restore_offset_sync` leaves the route switched and says so; a re-run finishes with the link as it started |
| `TestSyncPaused_DeclaredDisabledStaysOff` | A copy declared `disabled` is never turned on |
| `TestSyncOff_ContinuousClients_RoundTrip` | The round trip above with offset sync off on both copies and no baseline declared: kcp copies the offsets and never changes the link's config |

Every reset turns offset sync back on for any copy a test or a failed run left paused, and requires the `*` filter on both copies.

The route inspection (`route.go`) is untagged and unit-tested by `make test-go`.
