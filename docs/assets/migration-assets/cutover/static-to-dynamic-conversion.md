# Static-to-Dynamic Route Conversion Settings in the Migration Manifest

The `spec.staticToDynamicConversion` section of the migration manifest turns a static route that is bound to the source into the dynamic route a topic-based migration starts from. Every topic stays routed to the source, no data moves, and a `spec.dynamicMigration` manifest can run on the route right after.

```yaml
spec:
  staticToDynamicConversion:
    route:
      name: migration-route
      targetStreamingDomain: confluent-cloud
    policies:
      rolloutTimeout: 10m
```

A conversion selects no topics and has no `topicGroup`. The rest of the manifest (`source`, `target`, `clusterLink`, `gateway`) is the topic-based migration's. See the [conversion example](examples.md#static-to-dynamic-conversion). Only `rolloutTimeout`, `hotReloadTimeout`, and `gatewayConfigPort` apply to this section. See [Policies in the Migration Manifest](policies.md).

## Conversion checks

`execute` and `--dry-run` check the live Gateway custom resource (CR), both clusters, and the cluster link. A refusal lists every failing check together and changes nothing.

| Check | The run is refused when | Fix |
|---|---|---|
| `route exists` | The route isn't in the Gateway CR. | Correct `route.name`. |
| `route is static on the source domain` | The route is static but bound to `targetStreamingDomain`, has no `streamingDomain` binding, or binds a domain with no `bootstrapServerId`. | A route that is already on the destination, for example after an all-at-once migration, is out of scope. Otherwise fix the binding in the Gateway CR. |
| `target domain is declared` and `target domain declares exactly one bootstrap server id` | `targetStreamingDomain` isn't in the CR's `spec.streamingDomains`, or declares no bootstrap server ID or more than one. | Declare the destination with exactly one bootstrap server ID. |
| `route carries pre-staged auth for the target domain` | The route has no `security.cluster.<targetStreamingDomain>` block, or the block has no `secretStore` or no `authentication`. | Add the destination's swap authentication to the route. |
| `staged auth secrets exist` | A Secret that the staged authentication references doesn't exist. If kcp's Kubernetes identity can't read Secrets, the check is skipped with a warning instead (see [Permissions](../../technical-guides/migrations/gateway/permissions.md#kubernetes)). | Create the Secret. |
| `route carries no fence` | The route has a `fence` that blocks anything, kcp's own included, or a non-empty `rules.fencing`. | Find out what the fence is for, then remove it. The conversion replaces `rules`, so it would drop the fence. |
| `route uses the host (SNI) broker identification strategy` | The route uses the `port` strategy, or any strategy but `host`. | Switch the static route to host (SNI) first. That changes the broker addresses and needs client TLS, so it is a client-facing change you make outside kcp. |
| `route has client TLS` | The route has no `security.client.tls`. | Add client-to-Gateway TLS to the route. |
| `consumer offset sync disabled on link` | The cluster link's consumer offset sync is on. | Disable it. A dynamic route requires it off, and kcp doesn't change the link. |
| `source cluster matches the cluster link` and `target cluster matches the manifest` | A cluster's ID doesn't match the link or the manifest. | Correct the manifest or the link. |
| `dynamic route is kcp's starting shape` | The route is already dynamic but isn't exactly the route this conversion produces. | kcp doesn't rewrite a dynamic route it didn't produce. If a topic-based migration is under way, run `dynamicMigration` instead. |

A dynamic route that is exactly the route this conversion produces is a finished conversion, not a refusal. See [Interruptions](#interruptions).

The cluster link must exist, but it isn't a precondition check. If the link named in the manifest is missing, the run fails with `failed to produce the reconcile plan: reading cluster-link status: describing cluster link: ...`.

## Conversion steps

1. **Verify.** kcp checks that the Gateway CR is unchanged since the plan was made.
2. **Convert.** kcp replaces the route in one change. The route becomes `mode: dynamic` and binds the source and `targetStreamingDomain`. It sets `rules.routing.coordination.group` to the source and routes every topic (`.*`) to the source. It sets `rules.fencing` to an empty list. `security`, the endpoint, and the rest of the route are kept, and the static `fence` field is dropped.
3. **Confirm.** kcp waits until every Gateway pod serves the new route.

There is no fence, no offset sync, and no point of no return. kcp can always put the static route back.

## Effect on clients

- **The Gateway pods restart.** The destination's authentication Secret is mounted into the Gateway pods only after the route binds the destination. The change therefore always rolls the pods, with or without hot reload. `rolloutTimeout` is the policy that bounds the wait.
- **Clients reconnect.** Every connection on the route drops, clients reconnect to the same address, and consumer groups rebalance. Producers retry.
- **No record moves.** Both routes send every request to the source. The destination receives nothing, and groups keep committing on the source.
- **A pod can briefly fail to start.** A Gateway pod that restarts in the middle of the roll reads the new configuration before it has the Secret mount, and it can fail to start until the roll replaces it. The new pods are healthy.

## Refusals and fixes

The checks in [Conversion checks](#conversion-checks) list the fix for each refusal. `--dry-run` shows them without changing anything, and a refusal changes nothing in the Gateway CR.

## Interruptions

- **An unconfirmed change is rolled back.** If the dynamic route reaches the Gateway CR but kcp can't confirm it on every Gateway pod, kcp warns and restores the static route, which is safe because both routes send every topic to the source. If the restore also fails, the error says the CR might hold either route.
- **A change that never reached the CR stops the run.** There is nothing to undo.
- **A changed Gateway CR stops the run.** If the CR changed after the plan, kcp stops without writing to the Gateway.
- **A re-run reconciles from either shape.** A static route converts again. The route this conversion produces is a finished conversion, and kcp prints the nothing-to-do line below.

A finished conversion prints `Route conversion completed: <metadata.name>`. Re-running it prints `Route conversion completed: <metadata.name> — nothing to do: the route is already dynamic on its source domain`.

A dry run ends with one of these footers:

```text
Plan: route to dynamic on its source  (plan ready)
Plan: route already dynamic on its source  (nothing to do)
Plan: route to dynamic  (refused — no artifacts)
```

## Related content

- [Convert a static Gateway route to dynamic](../../technical-guides/migrations/gateway/static-to-dynamic-conversion.md)
- [Policies in the migration manifest](policies.md)
- [Run a migration cutover](running-a-cutover.md)
- [Example cutover manifests](examples.md)
