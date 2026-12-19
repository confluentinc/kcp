# Static-to-Dynamic Route Conversion Settings in the Migration Manifest

The `spec.staticToDynamicConversion` section of the migration manifest turns a static route that is bound to the source into the dynamic route a topic-based migration starts from. Every topic stays routed to the source, no data moves, and a `spec.dynamicMigration` manifest can run on the route right after.

```yaml
spec:
  staticToDynamicConversion:
    route:
      name: migration-route
      targetStreamingDomain: confluent-cloud
    consumerGroupCoordination: source # source | destination
    policies:
      rolloutTimeout: 10m
```

A conversion selects no topics and has no `topicGroup`. The rest of the manifest (`source`, `target`, `clusterLink`, `gateway`) is the topic-based migration's. See the [conversion example](examples.md#static-to-dynamic-conversion). The `rolloutTimeout`, `hotReloadTimeout`, and `gatewayConfigPort` policies always apply to this section. The `detectUnroutedCommitsDuration` and `offsetSyncConcurrency` policies take effect only when `consumerGroupCoordination` is `destination`. See [Policies in the Migration Manifest](policies.md).

## Consumer group coordination

`consumerGroupCoordination` sets which cluster coordinates consumer groups while the route is dynamic. It is `source` or `destination`, and it defaults to `source`. The choice holds for the life of the route: the topic-based migration and the dynamic-to-static conversion read it from the live route, and kcp never changes which cluster a dynamic route coordinates on while it stays dynamic. For how to choose, see [Choosing where coordination lives](../../technical-guides/migrations/gateway/overview.md#choosing-where-coordination-lives).

- **`source`.** The route coordinates consumer groups on the source. The conversion is the change described in [Conversion steps](#conversion-steps), with no fence and no pause. The dynamic-to-static conversion later moves the groups.
- **`destination`.** The route coordinates consumer groups on the destination. The conversion first fences the route, copies the groups' committed offsets from the source to the destination, and then converts. The dynamic-to-static conversion later needs no fence and no offset copy.

With `destination`, clients see a one-off pause, and these limits apply:

- Consumers must use the classic group protocol. KIP-848 consumers (`group.protocol=consumer`) can't use a dynamic route.
- A new source topic needs a mirror on the cluster link before any client commits on it.
- A mirror that a cluster link renames with `cluster.link.prefix` doesn't count as mirrored for the group check.

## Conversion checks

`execute` and `--dry-run` check the live Gateway custom resource (CR), both clusters, and the cluster link. A refusal lists every failing check together and changes nothing.

| Check | The run is refused when | Fix |
|---|---|---|
| `route exists` | The route isn't in the Gateway CR. | Correct `route.name`. |
| `route is static on the source domain` | The route is static but bound to `targetStreamingDomain`, has no `streamingDomain` binding, or binds a domain with no `bootstrapServerId`. | A route that is already on the destination, for example after an all-at-once migration, is out of scope. Otherwise fix the binding in the Gateway CR. |
| `target domain is declared` and `target domain declares exactly one bootstrap server id` | `targetStreamingDomain` isn't in the CR's `spec.streamingDomains`, or declares no bootstrap server ID or more than one. | Declare the destination with exactly one bootstrap server ID. |
| `route carries pre-staged auth for the target domain` | The route has no `security.cluster.<targetStreamingDomain>` block, or the block has no `secretStore` or no `authentication`. | Add the destination's swap authentication to the route. |
| `staged auth secrets exist` | A Secret that the staged authentication references doesn't exist. If kcp's Kubernetes identity can't read Secrets, the check is skipped with a warning instead (see [Permissions](../../technical-guides/migrations/gateway/permissions.md#kubernetes)). | Create the Secret. |
| `route carries no fence` | The route has a `fence` that blocks anything, or a non-empty `rules.fencing`. kcp's own static fence is not refused when you resume a destination-coordination run. | Find out what the fence is for, then remove it. The conversion replaces `rules`, so it would drop the fence. |
| `route uses the host (SNI) broker identification strategy` | The route uses the `port` strategy, or any strategy but `host`. | Switch the static route to host (SNI) first. That changes the broker addresses and needs client TLS, so it is a client-facing change you make outside kcp. |
| `route has client TLS` | The route has no `security.client.tls`. | Add client-to-Gateway TLS to the route. |
| `consumer offset sync disabled on link` | The cluster link's consumer offset sync is on. | Disable it. A dynamic route requires it off, and kcp doesn't change the link. |
| `source cluster matches the cluster link` and `target cluster matches the manifest` | A cluster's ID doesn't match the link or the manifest. | Correct the manifest or the link. |
| `dynamic route is kcp's starting shape` | The route is already dynamic but isn't exactly the route this conversion produces. | kcp doesn't rewrite a dynamic route it didn't produce. If a topic-based migration is under way, run `dynamicMigration` instead. |

With `consumerGroupCoordination: destination`, the run also checks consumer groups before it fences:

| Check | The run is refused when | Fix |
|---|---|---|
| `every source consumer group commits only on cluster-link topics` | A source consumer group has a committed offset on a topic that isn't mirrored on the cluster link. The refusal names the groups and topics. | Mirror the topic on the cluster link (a mirror topic with the same name on the destination), or retire the group (stop its consumers, then delete the group or its offsets on that topic with `kafka-consumer-groups --delete-offsets`), and re-run. Stopping the consumers alone doesn't clear the refusal, because the check reads the offsets the group has retained. |
| `no in-scope consumer group is active on the destination` | A group that exists on the source also has members on the destination. | Stop the destination members. A destination group with offsets and no members passes with a warning, because kcp overwrites its offsets. |
| `no in-scope consumer group is a share group on the destination` | A group that exists on the source also exists as a share group on the destination. | Delete the destination share group. |
| Credential checks | The source or destination credential can't list every consumer group or describe every topic, or the destination credential can't write consumer group offsets. | Grant what the refusal names. |

A source topic that is not mirrored and has no committed offsets gets a warning: a group's first commit on it fails until you mirror it. kcp runs the group checks again after the fence.

If the route is already dynamic and coordinates on the other cluster than `consumerGroupCoordination` declares, kcp refuses and names both values. kcp doesn't move coordination on a dynamic route. If the route is the conversion you meant, set `consumerGroupCoordination` to the value the route has.

A dynamic route that is exactly the route this conversion produces is a finished conversion, not a refusal. See [Interruptions](#interruptions).

The cluster link must exist, but it isn't a precondition check. If the link named in the manifest is missing, the run fails with `failed to produce the reconcile plan: reading cluster-link status: describing cluster link: ...`.

## Conversion steps

With `consumerGroupCoordination: source`:

1. **Verify.** kcp checks that the Gateway CR is unchanged since the plan was made.
2. **Convert.** kcp replaces the route in one change. The route becomes `mode: dynamic` and binds the source and `targetStreamingDomain`. It sets `rules.routing.coordination.group` to the source and routes every topic (`.*`) to the source. It sets `rules.fencing` to an empty list. `security`, the endpoint, and the rest of the route are kept, and the static `fence` field is dropped.
3. **Confirm.** kcp waits until every Gateway pod serves the new route.

With `source`, the conversion has no fence, no offset sync, and no point of no return. kcp can always put the static route back.

With `consumerGroupCoordination: destination`, the steps are:

1. **Fence.** kcp fences the static route, blocking client traffic on it.
2. **Verify fence.** kcp re-reads the live state and re-runs the group checks. If `detectUnroutedCommitsDuration` is set, kcp also takes two snapshots of the source groups' committed offsets that far apart. A change means a client commits to the source directly, bypassing the Gateway, and the run fails.
3. **Sync offsets.** kcp writes each in-scope group's committed offsets, with their metadata, to the destination. It refuses the whole copy if an offset is past its destination partition's high-water mark, and writes nothing. If a group has live members on the destination, kcp stops and unfences.
4. **Convert.** kcp replaces the route as above, with `rules.routing.coordination.group` set to the destination, and removes the fence. kcp confirms the change on every Gateway pod.

The copied offsets have no effect until the convert, because no client commits to the destination while the route still coordinates on the source. A failure before the convert removes the fence and restores the static route as it was.

## Effect on clients

- **The Gateway pods restart.** The destination's authentication Secret is mounted into the Gateway pods only after the route binds the destination. The change therefore always rolls the pods, with or without hot reload. `rolloutTimeout` is the policy that bounds the wait.
- **Clients reconnect.** Every connection on the route drops, clients reconnect to the same address, and consumer groups rebalance. Producers retry.
- **No record moves.** Both routes send every request to the source. The destination receives no record. With `source`, groups keep committing on the source. With `destination`, groups commit on the destination, which holds the copied offsets.
- **A one-off pause with `destination`.** The fence blocks client traffic on the route from the fence to the convert: about `detectUnroutedCommitsDuration` (if set), the offset copy, and two Gateway changes. Producers retry, so give them a `delivery.timeout.ms` longer than that. Consumers fetch nothing and can't commit. After the convert, consumers rejoin their group and resume from the copied offset. They might re-read a small amount of data. Nothing is skipped.
- **A pod can briefly fail to start.** A Gateway pod that restarts in the middle of the roll reads the new configuration before it has the Secret mount, and it can fail to start until the roll replaces it. The new pods are healthy.

## Refusals and fixes

The checks in [Conversion checks](#conversion-checks) list the fix for each refusal. `--dry-run` shows them without changing anything, and a refusal changes nothing in the Gateway CR.

## Interruptions

- **A killed run leaves the fence up (`destination`).** If you stop kcp (Ctrl+C, `SIGTERM`) or it crashes after the fence, the route keeps blocking client traffic until you re-run the same manifest, which resumes from kcp's own fence.
- **A failure before the convert unfences (`destination`).** If the verify or the offset copy fails, kcp removes the fence and restores the static route. A group with live members on the destination is such a failure: stop its destination members and re-run. Source-side clients need not stop for the offset copy, but the fence pauses the route.
- **An unconfirmed change is rolled back.** If the dynamic route reaches the Gateway CR but kcp can't confirm it on every Gateway pod, kcp warns and restores the static route, which is safe because both routes send every topic to the source. If the restore also fails, the error says the CR might hold either route.
- **A change that never reached the CR stops the run.** kcp has nothing to undo.
- **A changed Gateway CR stops the run.** If the CR changed after the plan, kcp stops without writing to the Gateway.
- **A re-run reconciles from either shape.** A static route converts again. The route this conversion produces is a finished conversion, and kcp prints the nothing-to-do line below.

A finished conversion prints `Route conversion completed: <metadata.name>`. Re-running it prints `Route conversion completed: <metadata.name> — nothing to do: the route is already dynamic on its source domain`.

A dry run ends with one of these footers. The second is the plan with destination coordination:

```text
Plan: route to dynamic on its source  (plan ready)
Plan: fence, group offsets to the destination, route to dynamic on its source  (plan ready)
Plan: route already dynamic on its source  (nothing to do)
Plan: route to dynamic  (refused — no artifacts)
```

## Related content

- [Convert a static Gateway route to dynamic](../../technical-guides/migrations/gateway/static-to-dynamic-conversion.md)
- [Policies in the migration manifest](policies.md)
- [Run a migration cutover](running-a-cutover.md)
- [Example cutover manifests](examples.md)
