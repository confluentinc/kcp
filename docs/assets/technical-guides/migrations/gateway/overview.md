# Gateway Migrations Overview

`kcp migration cutover execute` cuts clients over from your source Apache Kafka® cluster to Confluent Cloud without asking them to change their configuration. It does this through the Confluent Gateway: your applications connect to the Gateway, and a *route* on the Gateway decides which cluster their traffic reaches.

!!! important "Kubernetes and CFK only"
    kcp orchestrates Gateway migrations only when the Gateway runs on Kubernetes and is managed by Confluent for Kubernetes (CFK). kcp reads and updates the Gateway custom resource (CR) through the Kubernetes API, so a Gateway started directly from its Docker image, or by any other means, can't be migrated with `kcp migration cutover execute`. The Gateway images are published on Docker Hub as [`cpc-gateway`](https://hub.docker.com/r/confluentinc/cpc-gateway), [`confluent-gateway`](https://hub.docker.com/r/confluentinc/confluent-gateway), and [`confluent-gateway-for-cloud`](https://hub.docker.com/r/confluentinc/confluent-gateway-for-cloud).

A cutover changes where the route points, and the clients follow. A route has a *mode*, and the mode decides which kind of migration you can run:

| Route mode | Migration type            | Cuts over                    | Consumer group coordination |
| ---------- | ------------------------- | ---------------------------- | --------------------------- |
| `static`   | All-at-once (AAO)         | Every topic on the route, together | Moves with the cutover |
| `dynamic`  | Topic-based (TBM)         | Selected topics, in batches  | Pinned to the source or the destination for the life of the route, as you choose when you convert it |

Two conversions change the route's mode instead of moving topics. The *static-to-dynamic conversion* opens a topic-based migration by making a static route dynamic, and the *dynamic-to-static conversion* closes it out by making the route static after every topic has moved.

This page introduces the workflows. Each gets a detailed guide of its own. For the field-by-field manifest syntax, see the [migration manifest reference](../../../migration-assets/cutover/overview.md).

!!! note "How kcp picks the workflow"
    You declare the workflow in the migration manifest by including exactly one of `spec.staticMigration`, `spec.dynamicMigration`, `spec.dynamicToStaticConversion`, or `spec.staticToDynamicConversion`. kcp reads the live Gateway resource on every run and refuses to continue if the route's mode doesn't match what you declared. A static migration can only run on a static route, and a topic-based migration only on a dynamic one.

## How every cutover works

All three workflows follow the same shape. kcp keeps no state between runs: every run reconciles the manifest against the live Gateway, both clusters, and the cluster link, and continues from wherever the live state already is. If a run is interrupted, re-run the same command.

Resuming moves forward, and rolling back is only possible early on. Until the *point of no return*, a failure removes the fence and traffic returns to the source. After it, kcp never rolls back, and a failure leaves the fence in place until a re-run completes the migration. The point of no return is the start of the promote step for static and dynamic migrations, and the switch for a conversion.

1. **Fence.** The Gateway starts rejecting client traffic for the topics being moved, so nothing is written to the source while the destination catches up. Clients see errors they can retry, and they buffer in the meantime.
2. **Promote.** kcp promotes the mirror topics on the cluster link after they have caught up with the source.
3. **Switch.** kcp updates the route to point at the destination and removes the fence. Clients reconnect to the same Gateway address and land on Confluent Cloud.

Run `kcp migration cutover execute --dry-run` at any point to see the plan and any refusals without changing anything.

## Version requirements

- **Gateway 1.4.0 and later.** kcp v0.11.0 and later support Gateway 1.4.0 and later. For a Gateway on 1.3.x, upgrade the Gateway first or use kcp v0.10.x.
- **CFK 3.4.0 and later.** Dynamic routing is Early Access in Gateway 1.4 and CFK 3.4. See the [CFK release notes](https://docs.confluent.io/operator/current/release-notes.html).
- **Hot reload.** If the Gateway CR sets `spec.hotReload.enabled: true`, the operator's Gateway custom resource definition (CRD) must also declare `spec.configId`. kcp checks this before the fence. If the field is missing, kcp refuses and names the ways to proceed, one of which is setting `spec.hotReload.enabled: false` for the duration of the migration. For how kcp confirms each pod applied a change, see [How kcp verifies a Gateway change](limitations.md#how-kcp-verifies-a-gateway-change).

## Static routes (all-at-once)

A static route binds all of its traffic to one streaming domain. A static migration fences the route as a whole, promotes every selected mirror topic, and flips the route to the destination in a single cutover.

**Use it when**

- The workload can tolerate one short pause, and you would rather have one cutover than many.
- Topics are tightly coupled (for example [transactional workloads](../../transactions/discovery.md)) and must move together.
- You want consumer group coordination to move with the cutover, with the cluster link syncing committed offsets across.

**Things to know**

- The whole route pauses, not only the topics you selected. Topic selection only decides which mirrors are promoted and lag-checked.
- The route must already carry authentication for the destination, staged ahead of time, so the cutover itself needs no secret or auth change.
- Consumer offset sync should be on for the cluster link. kcp does not check this for a static route.
- The point of no return is the start of the promote step. After it starts, kcp never rolls back: a failure leaves the fence in place and the next run continues forward.

## Dynamic routes (topic-based)

A dynamic route binds two streaming domains, the source and the destination, and sends each topic to one or the other according to routing rules. A topic-based migration moves a *batch* of topics at a time: it fences only those topics, promotes their mirrors at zero lag, and updates the routing so those topics now go to Confluent Cloud. Everything else keeps flowing to the source.

The Gateway side of this, including the routing rules and fencing, is documented in [Migrate Topics Incrementally with Topic-Based Routing and Fencing](https://docs.confluent.io/private-cloud-gateway/current/gateway-topic-based-routing.html). Read it before planning a topic-based migration.

!!! warning "Early Access"
    Dynamic routing is an Early Access feature of Confluent Private Cloud Gateway 1.4, intended for evaluation and non-production testing. Its configuration schema might change before general availability. Fencing itself is generally available.

**Use it when**

- You want to migrate incrementally, application by application or domain by domain, with time to validate between batches.
- A single whole-route pause is not acceptable.
- You want a smaller blast radius for each step.

**Things to know**

- Each batch is its own manifest, and batches must contain disjoint topics.
- Resume an interrupted batch with a manifest that resolves to the same topics. If the set changes between runs (a topic added or removed, or a pattern that now matches a new topic), kcp treats the earlier fence as one you authored and leaves it on the route, so those topics stay blocked after the migration completes.
- The route must bind exactly two streaming domains, with consumer group coordination pinned to one of them. kcp reads the choice from the route, so a topic-based migration needs no setting for it. See [Choosing where coordination lives](#choosing-where-coordination-lives).
- The cluster link's consumer offset sync must be off, and kcp refuses to run otherwise. Consumer groups stay coordinated by the cluster the route pins them to while the route is dynamic.
- Transactions and share groups are not supported on a dynamic route. Migrate transactional workloads with a static migration.
- Consumers must use the classic group protocol. KIP-848 consumers (`group.protocol=consumer`) can't use a dynamic route at all, for the whole life of a topic-based migration. They work on a static route, so if you have them, use a static migration.
- Only the `host` broker identification strategy is supported, which requires TLS configuration on the route.
- SCRAM isn't supported for client or cluster authentication on a dynamic route. Use `PLAIN` or `OAUTHBEARER`.
- Topic auto-creation isn't supported, and some consumer group admin APIs are unavailable, so tools such as `kafka-consumer-groups` don't work against a dynamic route.
- Fencing pauses produce or consume traffic only. Producers with `acks=0` can't see the errors, so their records for fenced topics are silently dropped. Use `acks=1` or `acks=all`.
- A fence can't stop clients connected to the source directly. The check for producers that bypass the Gateway (`detectUnroutedProducersDuration`) is off by default in kcp.
- All members of a consumer group must connect through the route, or the group splits across two coordinators.
- A topic-based migration leaves the route dynamic. Finish the job with a conversion.
- Dynamic routes need Gateway 1.4.0 and later, and CFK 3.4.0 and later. See [Version requirements](#version-requirements).

## Static-to-dynamic conversion

A topic-based migration needs a dynamic route. A static-to-dynamic conversion changes a static route that is bound to the source into that dynamic route, bound to both clusters, with every topic still routed to the source and consumer group coordination pinned to the cluster you choose. No data moves.

**Use it when**

- You plan a topic-based migration and your route is static.
- You want kcp to build the starting route instead of editing the Gateway custom resource (CR) by hand.

**Things to know**

- The route must use the `host` broker identification strategy and have client TLS. A route on the `port` strategy is refused, and switching it is a client-facing change you make first.
- The destination's streaming domain and authentication must already be staged on the route, as for a static migration.
- The cluster link's consumer offset sync must be off.
- You choose where consumer group coordination lives with `consumerGroupCoordination`. The default, `source`, adds no pause. With `destination`, kcp fences the route, copies the groups' committed offsets, and then converts, which adds a one-off client pause. See [Choosing where coordination lives](#choosing-where-coordination-lives).
- The change always restarts the Gateway pods, with or without hot reload. Clients reconnect and consumer groups rebalance. No record moves.
- With source coordination, the conversion has no fence and no point of no return. If the change can't be confirmed, kcp restores the static route.

For the steps, see [Convert a static route to dynamic](static-to-dynamic-conversion.md).

## Dynamic-to-static conversion

After every topic on the cluster link has been migrated, the route is still dynamic. A conversion changes the route's mode from dynamic to static, bound to the destination. If the route coordinates consumer groups on the source, the conversion also copies each group's committed offsets across so that group coordination moves too. If the route already coordinates on the destination, nothing needs to move. Topics don't change. The route's mode does.

**Use it when**

- A topic-based migration has finished and you are ready to retire the source for these clients.
- Your clients include KIP-848 consumers, which can't connect through a dynamic route and so only come onto the migrated route after it is static.
- You want the route back in its simplest form.

**Things to know**

- A conversion selects no topics. The cluster link is its scope: every mirror topic on it must already be promoted, with the same name and partition count on both clusters.
- With source coordination, it briefly fences every topic on the route. kcp can watch committed offsets on the source for a window (set with `detectUnroutedCommitsDuration`, off by default) to catch consumers that bypass the Gateway, and fails if it sees any.
- With source coordination, consumers rejoin their group on the destination after the switch and resume from the copied offset. They might re-read a small amount of data. Nothing is skipped.
- With source coordination, the switch is the point of no return. A failure before it removes the fence and leaves the route as it was.
- With destination coordination, kcp runs no fence and copies no offsets: it makes a single switch, so closing out adds no client pause. If the switch can't be confirmed, kcp restores the dynamic route.
- The conversion is refused for a cluster link that uses `cluster.link.prefix`, with either coordination.
- With source coordination, the conversion is also refused for consumer groups that commit offsets on topics outside the link.

## Choosing where coordination lives

A dynamic route pins consumer group coordination to one of its two clusters for the life of the route. You choose which one when you run the static-to-dynamic conversion, with `spec.staticToDynamicConversion.consumerGroupCoordination`. The value is `source` (the default) or `destination`. A topic-based migration and the dynamic-to-static conversion read the choice from the live route, so you declare it once.

Two things drive the choice.

- **Where the pause happens.** Moving consumer group offsets from the source to the destination needs a fence and client downtime. With source coordination that happens at the end, in the dynamic-to-static conversion. With destination coordination it happens at the start, in the static-to-dynamic conversion, and closing out needs no pause.
- **Which topics can take commits.** A coordinator accepts a commit only for a topic and partition it holds. With source coordination, groups can't commit on a topic that exists only on the destination, and commits stop for a topic you delete on the source but keep on the destination. Destination coordination avoids both.

| | Source coordination | Destination coordination |
| --- | --- | --- |
| Pause at the static-to-dynamic conversion | None | One-off: fence, offset copy, convert |
| Pause at the dynamic-to-static conversion | Fence and offset copy | None |
| Topics created only on the destination | Commits fail | Commits work |
| New source topics | Commits work | Need a mirror on the cluster link first |

With destination coordination, the destination must hold every topic that a consumer group commits on. That has these consequences:

- A source topic that isn't mirrored on the cluster link can't take commits. The static-to-dynamic conversion refuses if any consumer group has a committed offset on such a topic, and names the groups and topics. Mirror the topic, or retire the group (stop its consumers, then delete the group or its offsets on that topic), and run again. Stopping the consumers alone isn't enough, because the check reads the offsets the group has retained.
- A new source topic needs a mirror on the cluster link before any client commits on it. A first commit on an unmirrored topic fails. kcp warns about unmirrored topics that no group has committed on yet, and a topic-based migration warns about groups that commit on topics outside the link.
- A mirror that a cluster link renames with `cluster.link.prefix` doesn't count as mirrored for the group check.
- The conversion needs a window in which the groups it copies have no live members. If a group has live members on the destination, kcp stops and removes the fence. Clients on the source don't need to stop for the offset copy, but the fence pauses the route.
- All members of a group still connect through the route, and consumers must use the classic group protocol. KIP-848 consumers (`group.protocol=consumer`) can't use a dynamic route with either choice.

kcp never changes which cluster a dynamic route coordinates on while it stays dynamic. If the route is dynamic and its coordination differs from `consumerGroupCoordination`, kcp refuses and names both values.

## Choose a workflow

| If you need…                                              | Choose                              |
| --------------------------------------------------------- | ----------------------------------- |
| One cutover and one pause for everything on the route     | Static migration                    |
| To move topics in stages and validate in between          | Static-to-dynamic conversion if the route is static, dynamic migration, then dynamic-to-static conversion |
| Topics that must move together to preserve transactions   | Static (dynamic routes don't support transactions) |
| KIP-848 consumers                                         | Static migration (dynamic routes don't support them) |
| The smallest pause per step                               | Dynamic migration                   |

kcp changes a route's mode in both directions: static to dynamic with a [static-to-dynamic conversion](static-to-dynamic-conversion.md), and dynamic to static with a [dynamic-to-static conversion](dynamic-to-static-conversion.md). To run a topic-based migration on a route that is static today, convert it first. Two things to check first:

- A dynamic route needs the `host` broker identification strategy and client TLS. If the static route uses something else, kcp refuses the conversion, and changing the route affects how clients connect, so plan it as a separate change ahead of the migration.
- KIP-848 consumers and transactional producers can't use a dynamic route. If the route has any, use a static migration instead.

## Next steps

- [Migrate with a static route](static-migration.md): the step-by-step guide for an all-at-once migration.
- [Migrate with a dynamic route](dynamic-migration.md): the step-by-step guide for a topic-based migration.
- [Convert a static route to dynamic](static-to-dynamic-conversion.md): the step-by-step guide for starting a topic-based migration from a static route.
- [Convert a dynamic route to static](dynamic-to-static-conversion.md): the step-by-step guide for closing out a topic-based migration.

## Related content

- Confluent Documentation: [Migrate Topics Incrementally with Topic-Based Routing and Fencing](https://docs.confluent.io/private-cloud-gateway/current/gateway-topic-based-routing.html): the Gateway's own documentation for dynamic routes and fencing.
- [Permissions](permissions.md): what each identity needs, and what you see when a grant is missing.
- [Idempotency and resumability](idempotency.md): what a re-run does and doesn't do.
- [Gateway migration limitations](limitations.md): limits of kcp itself, beyond the Gateway's.
- [Migration manifest reference](../../../migration-assets/cutover/overview.md): every manifest field, with annotated examples for [static](../../../gateway-examples/gateway-static-migration.yaml), [dynamic](../../../gateway-examples/gateway-dynamic-migration.yaml), and [conversion](../../../gateway-examples/gateway-route-conversion.yaml) manifests.
- [Discover transactional workloads](../../transactions/discovery.md): find the topics that must move together before you plan batches.
