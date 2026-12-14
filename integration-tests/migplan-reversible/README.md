# migplan-reversible live integration tests

LIVE, local-only integration tests for the `reversibleStaticMigration` reconcile
path (`migplan.Reconcile` and `execute --dry-run`'s plan) against two
`cp-server` clusters joined by a bidirectional cluster link. Gated behind
`//go:build e2e`. Requires Docker and a Go toolchain. There is no gateway: each
test reads a static gateway CR fixture from `testdata/`.

It is its own compose project, on its own ports, so its bidirectional link
can't affect the one-way link of `integration-tests/migplan`.

## Environment

| Cluster | Kafka (PLAINTEXT) | REST v3                  | cluster_id               |
| ------- | ----------------- | ------------------------ | ------------------------ |
| source  | `localhost:19192` | `http://localhost:18190` | `6ub6fPVJRzKjE4i-REkq-A` |
| dest    | `localhost:29192` | `http://localhost:28190` | `LKsbYRvfTM-TVXKjdjgdxA` |

`setup.sh` provisions:

- `rev.a` and `rev.b` (3 partitions) on the source.
- `rev-link`, created on both clusters with `link.mode=BIDIRECTIONAL`,
  `consumer.offset.sync.enable=true`, `consumer.offset.sync.ms=5000` and the
  single `*` `LOCAL_MIRROR` group filter (the manifest declares both copies'
  baseline `enabled`). Dest's copy reaches the source at
  `source:29092`, the source's copy reaches dest at `dest:39092`.
- `rev.a` and `rev.b` mirrored on dest, ACTIVE; the source copy has no rows.
- 100 records on `rev.a`, and group `g-rev` committed part way on the source.
- `rev-half`, created on dest only (the source keeps just a nameless
  `UNMANAGED_SOURCE` placeholder).

The manifest (`testdata/manifest.yaml`) maps domain `cp` to the source and `cc`
to dest. The gateway fixtures bind the static route to `cp` (unfenced or
fenced) or `cc`.

## Tests

Each test that changes cluster state (a reversal, a link config, a paused
mirror, a group, a topic) restores it in `t.Cleanup` and waits for the mirror
rows and the link to settle, so the tests run in any order. A test that leaves
a topic in a state no mirror operation undoes (failed over) mirrors a topic of
its own and deletes it on both clusters, which drops its rows from both copies
of the link.

| Test | Covers |
| ---- | ------ |
| `TestReversiblePlanTowardTargetLive` | the never-reversed link: the real `*` group filter passes, `g-rev` is in scope |
| `TestReversibleStopPointsLive` | the plan at every point a run can stop: forward toward `cc` (not started; fenced with nothing, `rev.a` in flight, `rev.a` or both reversed; finished) and backing out to `cp` (fenced with nothing reversed; `rev.a` in flight refuses; `rev.a` or both reversed; a back-out stopped after `rev.a` went back) |
| `TestReversibleReadyToUnfenceLive` | the unfence check onto each side: never reversed, mid-reversal, both reversed |
| `TestReversiblePlanTowardSourceLive` | both reversed, route on `cc`, `writableOn: cp`: reverse both on the source copy |
| `TestReversibleNothingToDoLive` | route on `cp`, unfenced, `writableOn: cp`: nothing to do |
| `TestReversibleRefusesEmptySelectionLive` | a pattern matching no source topic, before and after a flip: refused |
| `TestReversibleRefusesUnselectedLinkMirrorLive` | `rev.b` is on the link but not selected |
| `TestReversibleRefusesTopicWritableOnBothLive` | a topic failed over on dest before any reversal (no row, `STOPPED`), and on the source after a reversal (both `STOPPED`) |
| `TestReversibleRefusesPausedMirrorLive` | `rev.b`'s mirror paused on dest |
| `TestReversibleRefusesSwappedDomainsLive` | swapped domain names fail the clients-on-the-writable-copy check |
| `TestReversibleRefusesWrongSourceClusterLive` | `spec.source.bootstrapServers` reaches dest, not the pinned source cluster |
| `TestReversibleRefusesHalfCreatedLinkLive` | `rev-half` was never created on the source cluster |
| `TestReversibleRefusesBrokenLinkLive` | the target copy's `bootstrap.servers` can't resolve, so it reports a `link_error` |
| `TestReversibleAcceptsOffsetSyncOnWithoutPauseLive` | no `consumerOffsetSync` declared, sync on with the `*` filter on both copies: plans, sync stays on through the run |
| `TestReversibleRefusesBadFilterWithoutPauseLive` | no `consumerOffsetSync` declared, a prefixed filter on the source copy, which syncs live: refused |
| `TestReversibleRefusesNonStarFilterLive` | a prefixed group filter on the source copy |
| `TestReversibleRefusesActiveGroupOnEnteredSideLive` | `g-rev` has members directly on dest |
| `TestReversibleRefusesOffLinkCommitsLive` | `g-offlink` commits on a source topic off the link |
| `TestPauseAndRestoreLeaveTheLinkAsItWasLive` | kcp's own pause and restore on both copies: only `consumer.offset.sync.enable` changes, the stored filter survives byte for byte, and every link config ends as it started |
| `TestSyncStopsWhilePausedAndResumesAfterRestoreLive` | while kcp has sync paused, a source commit never reaches dest; after the restore the link carries it |
| `TestReversibleAcceptsSyncOffWithBaselineLive` | with `consumerOffsetSync.pause` declared, a copy with sync off plans with a warning and an owed restore |
| `TestReversibleRestoreOnlyLive` | both topics on `cc`, the source copy left paused: the plan is the restore alone |
| `TestReversibleBadFilterWarnsOnlyBehindTheFenceLive` | a prefixed filter refuses a fresh run, but behind kcp's fence it is a warning |

The pause tests that watch offsets arrive turn off `rev-half`'s offset sync for their duration. Before
CP 8.3 a link's offset sync writes to every mirror topic on its cluster, whichever link owns it, so on cp-server
8.1.2 `rev-half` would keep syncing `rev.a`'s groups while kcp has `rev-link` paused.

## Running

```bash
make test-migplan-reversible   # setup, run, teardown
# or by hand:
bash integration-tests/migplan-reversible/setup.sh
go test -tags e2e -count=1 -v ./integration-tests/migplan-reversible/...
bash integration-tests/migplan-reversible/teardown.sh
```
