# Route Conversion Settings in the Migration Manifest

The `spec.dynamicToStaticConversion` section of the migration manifest replaces the dynamic route
that a topic-based migration leaves behind with a static route bound to the destination, after every topic on the cluster link
is migrated and the last batch has switched. If the route coordinates consumer groups on the source, it copies their committed offsets
to the destination, and if it already coordinates on the destination, it only switches the route.

A topic-based migration leaves its route dynamic: each migrated topic is
routed to the destination by a routing condition, and consumer-group
coordination stays pinned to the cluster named by the route's `coordination.group` (see
[`consumerGroupCoordination`](static-to-dynamic-conversion.md#consumer-group-coordination)).
kcp reads that from the live route, so this section has no setting for it.

```yaml
spec:
  dynamicToStaticConversion:
    route:
      name: migration-route
      targetStreamingDomain: confluent-cloud
```

A conversion selects no topics: the cluster link is its scope. The rest of
the manifest (`source`, `target`, `clusterLink`, `gateway`) is the topic-based
migration's. See the [conversion example](examples.md#route-conversion).

## Source and destination coordination

The conversion follows the route's coordination.

- **Source coordination.** The route coordinates consumer groups on the source, so the conversion moves them: it fences the route, copies the groups' committed offsets, and switches. The rest of this page describes this flow.
- **Destination coordination.** The route already coordinates consumer groups on the destination, and the destination holds their committed offsets. The conversion runs in direct mode, as described in [Direct mode](#direct-mode).

## Conversion checks

With source coordination, `execute` and `--dry-run` check the following against the live Gateway custom resource (CR), both clusters,
and the cluster link:

- **The route.** It is dynamic and binds exactly two streaming domains, with
  `coordination.group` on the source. `targetStreamingDomain` is one of them,
  and its binding carries a `bootstrapServerId`. The route carries
  `security.cluster.<targetStreamingDomain>` auth. It has no fence kcp didn't
  write and no route-level fence. The cluster link's consumer offset sync is
  disabled.
- **The cluster link is the scope.** A route pairs with one link, so the link
  must be the one every batch on the route used: topics migrated over another
  link are outside the scope, and a group that commits on one refuses the
  conversion. Every mirror topic on the link must be
  promoted (`STOPPED`), named as on the source (no `cluster.link.prefix`),
  present on the destination with the same partition count as on the source,
  and routed to the destination by the dynamic route. At least one topic must
  be promoted.
- **Consumer groups.** A source group whose committed offsets are all on link
  topics is in scope, and its offsets are copied. A group with any committed
  offset on a topic that is not on the link refuses the conversion: after the
  switch that topic is not reachable through the route, or the group belongs
  to a client outside it. An in-scope group with live members on the
  destination refuses too. An in-scope group that exists there with no members gets a
  warning, because kcp overwrites its offsets. Source topics that are not
  on the link and that no group commits on get a warning: after the switch the
  route sends their traffic to the destination.
- **Credentials.** The source and destination credentials must be able to
  list every consumer group and describe every topic (a credential that sees
  part of a cluster would hide a group or a topic from these checks), and the
  destination credential must be able to write consumer-group offsets (`READ`
  on the groups and the topics). On an MSK IAM source, listing every group and
  describing every topic need the `kafka-cluster:DescribeGroup` and
  `kafka-cluster:DescribeTopic` actions on every group and topic resource.

Keep the cluster link and the source topics until the conversion has run. The
link's mirror topics are the conversion's only record of which topics were
migrated, and kcp works out the in-scope consumer groups from those topics, so a
deleted link leaves it nothing to read and the run fails with an error reading
the link's mirror topics rather than a purpose-written refusal. Deleting a source
topic purges its groups' committed offsets, so kcp has nothing to copy for it.

## Conversion steps

1. **Fence.** kcp adds its conversion fence, `{topicPatterns: ['.*'],
   blocked: true}`, at the head of the route's `rules.fencing`, blocking every
   topic on the route.
2. **Verify.** On data read after the fence, kcp re-runs the route checks
   that decide whether the route can be converted (dynamic, two domains,
   `coordination.group` on the source, `targetStreamingDomain` one of them,
   consumer offset sync disabled), confirms its own conversion fence is still
   on the route, and re-runs the credential, cluster-link scope, and
   consumer-group checks. It does not repeat the checks on the route's
   contents (the target binding's `bootstrapServerId`, the
   `security.cluster.<targetStreamingDomain>` auth, no fence kcp didn't write,
   no route-level fence) or the warnings about topics outside the link. Those
   run before the fence. It then takes two snapshots of every source group's
   committed offsets, `detectUnroutedCommitsDuration` apart, but only when it
   is set (minimum `10s`; the default, `0s`, skips the check and the first
   snapshot is the one synced). A change means a client is committing to the
   source directly, bypassing the Gateway, and the run fails.
3. **Sync offsets.** kcp writes the in-scope groups' committed offsets, with
   their metadata, to the destination. It refuses the whole sync if an offset
   is past its destination partition's high-water mark.
4. **Switch.** kcp replaces the route with a static route bound to
   `targetStreamingDomain`, with no `rules` (so no fence) and no
   `streamingDomains`. `security` and the rest of the route are kept.

**The switch is the point of no return.** A failure before it removes the
fence and leaves the route as it was. Offsets already written to the
destination have no effect until the switch. Each Gateway change is confirmed
on every Gateway pod, as in a migration.

## Direct mode

With destination coordination, the conversion has two steps and no fence:

1. **Initialize.** kcp re-reads the route and checks that it can be converted.
2. **Switch.** kcp replaces the route with a static route bound to `targetStreamingDomain`, with no `rules` and no `streamingDomains`. `security` and the rest of the route are kept. kcp confirms the change on every Gateway pod.

kcp doesn't fence the route, doesn't copy offsets, and doesn't run the group credential checks (list, describe, and offset-write), the consumer group checks, the split-brain check, or the share group check, because no group moves. kcp doesn't read any consumer group either, so a credential without group permissions can still run it. The route checks, the topic describe credential checks on both clusters, and the cluster link topic checks still apply: every mirror topic on the link must be promoted, named as on the source, present on the destination with the same partition count, and routed to the destination. The conversion refuses a route that still carries kcp's conversion fence from an earlier run. Remove kcp's entry from `rules.fencing`, or restore the unfenced dynamic route, and re-run.

Source topics that are not on the cluster link get a warning, without a refusal: after the switch the route sends their traffic to the destination, which has no copy of them. Migrate them first if anything on the route still reads or writes them.

Clients see no pause from kcp. A Gateway without hot reload still rolls its pods on the switch, so connections drop briefly and clients reconnect to the same address. Consumers don't rejoin their groups because of a coordinator change, because the coordinator is already the destination. Without hot reload, a consumer that stays disconnected past its session timeout while the pods roll rejoins its group and re-reads the records it hadn't committed. No record is lost.

If kcp can't confirm the switch, it restores the dynamic route, because the dynamic and static routes behave the same on the data path when coordination is already on the destination. If the switch never reached the Gateway custom resource (CR), nothing changed and nothing is restored. If the restore also fails, the error says to inspect the Gateway. If the CR changed after the plan, kcp stops without writing to the Gateway.

## Effect on clients

This section describes source coordination. In direct mode, see [Direct mode](#direct-mode).

- **A pause.** Every topic on the route is blocked from the fence to the
  switch: about `detectUnroutedCommitsDuration` (if set) plus two Gateway reloads.
  Producers retry, so give them a `delivery.timeout.ms` longer than that.
  Consumers fetch nothing and can't commit.
- **A rejoin, and possibly a re-read.** After the switch, consumers' group
  coordinator is on the destination. Each consumer's first commit or heartbeat
  there fails (the destination doesn't know its member), so it
  rejoins its group and resumes from the copied offset. It might read again what
  it fetched between the switch and that first failed commit or heartbeat, and
  what it consumed just before the fence but couldn't commit. The first part is up
  to one poll (`max.poll.records`) for a consumer that commits after every
  batch, and up to the backlog the fence built for a consumer that auto-commits.
  This is expected at-least-once behavior. Nothing is skipped.
- **KIP-848 consumers.** Consumers that use the group protocol from Kafka
  Improvement Proposal (KIP) 848 (`group.protocol=consumer`) can't use a
  dynamic route at all. They work after the route becomes static.

## Refusals and fixes

| Refusal | Fix |
|---|---|
| A link topic's mirror is `ACTIVE`, not promoted | Migrate it in a topic-based migration batch, or promote it if nothing uses it. |
| A link topic's promotion is still in progress | Wait for it to reach `STOPPED`, then re-run. |
| The route sends a link topic to the source | Finish that topic's batch (re-run `execute` on its manifest) before converting. |
| A link topic has more partitions on the destination than on the source | Add partitions to the source copy to match, set the affected groups' offsets on the new partitions, then re-run. |
| A link topic has fewer partitions on the destination than on the source, or a partition count can't be read | Make the destination match the source, or re-run if the read failed. The conversion refuses until the counts agree. |
| A mirror is named differently on the destination | Conversions don't support a cluster link with `cluster.link.prefix`. |
| No topic on the link is promoted | Migrate the route's topics first: a conversion closes a topic-based migration. |
| A group commits on a topic that is not on the link | Migrate that topic, delete the group's stale offsets on it (`kafka-consumer-groups --delete-offsets`) or the group itself, or stop or move the application outside this route that owns it. |
| An in-scope group has members on the destination | Stop the destination members first. |
| A credential can't list every group, describe every topic, or write offsets | Grant what the refusal names, then re-run. |
| The route has a fence kcp didn't write | Find out what it is for first. If it is an unfinished topic-based migration batch's, finish that batch (rerun `kcp migration cutover execute` on its manifest): removing its fence would send producers back to a source topic the link no longer mirrors. Otherwise remove it: the conversion would drop it. |
| The route has a route-level fence | Remove it: the static route would enforce it. |
| Committed offsets changed after the fence | A client commits to the source directly. Send it through the Gateway, then re-run. |

A refusal before the fence changes nothing, and `--dry-run` shows it.

## Interruptions

This section describes source coordination. In direct mode, an unconfirmed switch restores the dynamic route, so a re-run starts again from the dynamic route.

- **A killed run leaves the fence up.** kcp doesn't clean up when it is
  stopped (Ctrl+C, `SIGTERM`, or a crash), so the route keeps blocking every topic until you re-run the same manifest, which
  resumes.
- **A refusal with the fence up warns.** If a re-run is refused while kcp's
  fence is on the route, kcp says so: the route keeps blocking every topic
  until you fix the refusal and re-run, or remove kcp's entry from
  `rules.fencing` by hand.
- **A failed switch keeps the fence.** If the static route never reached the
  Gateway CR, fix the cause and re-run to finish. If it reached the CR but
  couldn't be confirmed, the Gateway CR already holds the static route, and
  the Gateway pods may still serve the fenced dynamic route. A re-run checks
  the pods before doing anything: it is refused while they don't serve the
  CR, and finishes once they do.
- **A changed Gateway CR stops the run.** If the Gateway CR changes while the
  conversion runs (its `metadata.generation` is not the one kcp's own last
  write left), kcp stops without writing to the Gateway and keeps its fence.
  The next run checks the Gateway pods before doing anything.
- **A finished conversion re-runs as nothing to do.**

## Related content

- [Convert a dynamic Gateway route to static](../../technical-guides/migrations/gateway/dynamic-to-static-conversion.md)
- [Policies in the migration manifest](policies.md)
- [Run a migration cutover](running-a-cutover.md)
- [Example cutover manifests](examples.md)
