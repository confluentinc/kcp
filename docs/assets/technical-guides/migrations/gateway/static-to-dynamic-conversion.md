# Convert a Static Gateway Route to Dynamic

A conversion turns a static route on Confluent Gateway into the dynamic route that a topic-based migration needs. The route stays bound to the source, every topic is still routed to the source, and no data moves.

You run it before the first batch of a [dynamic migration](dynamic-migration.md). Without it, you edit the Gateway custom resource (CR) by hand to bind both clusters and pin consumer group coordination to the source or the destination, as you choose. After the conversion, clients connect to the same Gateway address.

This guide walks through the prerequisites, the migration manifest, and a conversion run. For how conversions fit with the other migration types, see [Gateway migrations](overview.md).

<!-- prettier-ignore -->
!!! warning "Early Access"
    Dynamic routing is an Early Access feature of Confluent Private Cloud Gateway 1.4, intended for evaluation and non-production testing. Its configuration schema might change before general availability.

## Prerequisites and limitations

**Gateway**

- The Gateway runs on Kubernetes and is managed by Confluent for Kubernetes (CFK). kcp reads and patches the Gateway CR, so a Gateway started any other way can't be converted.
- The route is static and bound to the source. A route that is static on the destination, for example after an all-at-once migration, can't be converted.
- The route uses the host (SNI) broker identification strategy and has client TLS (`security.client.tls`). A dynamic route needs both, and the Gateway rejects a dynamic route on the `port` strategy. If your route uses `port`, switching it to host is a client-facing change (broker addresses, client TLS, DNS) that you make on the static route first, outside kcp.
- The destination is staged. It is declared in the CR's `spec.streamingDomains` with exactly one bootstrap server ID, the route carries `security.cluster.<domain>` authentication for it (a `secretStore` and an `authentication` block), and the Secrets it references exist. This is the same staging a [static migration](static-migration.md) needs.
- The route carries no fence, in `fence` or in `rules.fencing`. The conversion replaces `rules`, so it would drop a fence, and kcp refuses instead.
- Gateway 1.4.0 and later, and CFK 3.4.0 and later. See [Version requirements](overview.md#version-requirements).

**Cluster link**

- The cluster link that the topic-based migration will use exists. A conversion doesn't touch it.
- Consumer offset sync is off for the link (`consumer.offset.sync.enable=false`). A dynamic route requires it, and kcp refuses otherwise. kcp doesn't change the link.

**Clients**

- Clients that connect through the route reconnect when the Gateway pods restart, and consumer groups rebalance. Producers retry, so give them a `delivery.timeout.ms` longer than the roll.
- KIP-848 consumers (`group.protocol=consumer`) and transactional producers can't use a dynamic route. If the route has any, use a [static migration](static-migration.md) instead.

**Limitations**

- The change always restarts the Gateway pods, with or without hot reload. See [How a conversion works](#how-a-conversion-works).
- With source coordination, a conversion doesn't check mirror topics, lag, or consumer groups. Those are checks of the topic-based migration that follows.

**Access**

- Credentials for the source, the destination Apache Kafka® listener, and the cluster link REST API, each as a [credentials file](../../../migration-assets/cutover/credentials.md).
- A Kubernetes identity that can read and patch the Gateway CR, read its Deployment, and list its pods. See [Permissions](permissions.md) for the full Role.
- Optionally, `get` on Secrets in the Gateway's namespace. kcp then checks that every Secret the staged destination auth references exists, by name, without reading its contents. Without the grant, kcp skips the check and warns, and a missing Secret shows up only when the new Gateway pods fail to start. See [Permissions](permissions.md#kubernetes).

## How a conversion works

kcp keeps no state between runs. Each run reconciles the manifest against the live Gateway and continues from wherever it is. For a conversion the stages are:

1. **Verify.** kcp checks that the Gateway CR is unchanged since the plan was made.
2. **Convert.** kcp replaces the route in one change: `mode: dynamic`, the source and the destination as its two streaming domains, `coordination.group` on the source, and a catch-all condition (`topicPatterns: ['.*']`) that routes every topic to the source. The route's `security` and the rest of its settings are kept.
3. **Confirm.** kcp waits for every Gateway pod to serve the new route.

The destination's authentication Secret is mounted into the Gateway pods only after the route binds the destination, so the change always rolls the pods, with or without hot reload. [`rolloutTimeout`](../../../migration-assets/cutover/policies.md#policies-rollouttimeout) bounds the wait, and [`hotReloadTimeout`](../../../migration-assets/cutover/policies.md#policies-hotreloadtimeout) bounds the window before kcp notices the roll.

With source coordination, a conversion has no fence, no offset sync, and no point of no return. If the dynamic route reaches the CR but kcp can't confirm it on every pod, kcp restores the static route. That is safe because both routes send every topic to the source.

## Conversion with destination coordination

Set `consumerGroupCoordination: destination` to pin consumer group coordination to the destination. The conversion then moves the groups at the start of the migration, so the dynamic-to-static conversion later needs no pause. For the trade-offs, see [Choosing where coordination lives](overview.md#choosing-where-coordination-lives). The stages are:

1. **Fence.** kcp fences the static route, so client traffic on it is blocked.
2. **Verify fence.** kcp re-checks the route and the consumer groups on live data. Every group that has a committed offset must commit only on topics mirrored on the cluster link. If you set `detectUnroutedCommitsDuration`, kcp also watches the source groups' committed offsets for that window and fails if they change.
3. **Sync offsets.** kcp copies the groups' committed offsets from the source to the destination. A group with live members on the destination, or an offset past the destination's high-water mark, stops the run and unfences the route.
4. **Convert.** kcp replaces the route as above with `coordination.group` on the destination, and removes the fence.

Plan for these effects:

- Clients see a one-off pause, from the fence to the convert. Producers retry, so give them a `delivery.timeout.ms` longer than the pause. After the convert, consumers rejoin their group and resume from the copied offset. They might re-read a small amount of data. Nothing is skipped.
- Consumers must use the classic group protocol. KIP-848 consumers (`group.protocol=consumer`) can't use a dynamic route.
- A new source topic needs a mirror on the cluster link before any client commits on it, and a mirror renamed by `cluster.link.prefix` doesn't count as mirrored.
- The credentials need to list every consumer group, describe every topic, and write consumer group offsets on the destination. The conversion refuses otherwise and names the grant.
- `--dry-run` reports the group checks and refusals without fencing anything.

A run that stops after the fence leaves the fence on the route. Re-run the same manifest to resume.

## What clients see

- **A reconnect.** The Gateway pods restart, every connection on the route drops, and clients reconnect to the same address. Consumer groups rebalance.
- **Nothing moves.** Every produce and fetch request goes to the source before and after the conversion. The destination receives no record. Group requests go to the source before the conversion, and with destination coordination they go to the destination afterward.
- **A transient pod failure.** A Gateway pod that restarts in the middle of the roll reads the new configuration before it has the destination's Secret mount, and it can fail to start until the roll replaces it. The new pods are healthy.

## Set up

### 1. Prepare the static route

Before you write the manifest:

- The route meets the Gateway prerequisites above, and the link's consumer offset sync is off.
- The applications that use the route can tolerate a reconnect and a rebalance.

### 2. Write the migration manifest

The manifest declares the conversion with [`spec.staticToDynamicConversion`](../../../migration-assets/cutover/static-to-dynamic-conversion.md). Everything outside that section is the same as in the [dynamic migration](dynamic-migration.md#3-write-the-migration-manifest), so you can start from that manifest. Every credentials field is a path to a credentials file, and the manifest holds no secrets.

```yaml
apiVersion: kcp.confluent.io/v1alpha1
kind: GatewayMigration

metadata:
  name: msk-prod-to-cc-to-dynamic

spec:
  source:
    type: msk # msk | apache-kafka
    bootstrapServers:
      - b-1.msk-prod.abc123.c2.kafka.us-east-1.amazonaws.com:9096
    credentials: /etc/kcp/source-creds.yaml

  target:
    type: confluent-cloud # confluent-cloud | confluent-platform
    clusterId: lkc-abc123
    kafka:
      bootstrapServers:
        - pkc-xxxxx.us-east-1.aws.confluent.cloud:9092
      restEndpoint: https://pkc-xxxxx.us-east-1.aws.confluent.cloud:443
      clusterCredentials: /etc/kcp/dest-kafka-creds.yaml

  clusterLink:
    name: msk-to-cc # the link the topic-based migration will use
    linkCredentials: /etc/kcp/link-creds.yaml

  gateway:
    namespace: confluent
    cr-name: gateway-initial

  staticToDynamicConversion:
    route:
      name: migration-route # the static route to convert
      targetStreamingDomain: confluent-cloud # the domain the route adds beside its source
    policies:
      rolloutTimeout: 10m
```

[`rolloutTimeout`](../../../migration-assets/cutover/policies.md#policies-rollouttimeout) defaults to no deadline, so a rollout that never converges waits indefinitely. Set one. A conversion manifest has no `topicGroup` and no batch policies. To choose where consumer group coordination lives, add [`consumerGroupCoordination`](../../../migration-assets/cutover/static-to-dynamic-conversion.md#consumer-group-coordination) beside `route`: `source` (the default) or `destination`. The `detectUnroutedCommitsDuration` and `offsetSyncConcurrency` policies take effect only with `destination`.

The complete annotated manifest is [`gateway-static-to-dynamic-conversion.yaml`](../../../gateway-examples/gateway-static-to-dynamic-conversion.yaml). Every field and policy default is in the [migration manifest reference](../../../migration-assets/cutover/overview.md).

### 3. Dry run

```bash
kcp migration cutover execute --migration-yaml migration.yaml --dry-run
```

A dry run validates the manifest and credentials, reads the live Gateway CR and the cluster link, and prints the route checks. It changes nothing and exits non-zero if the plan is refused. Run it until it passes. A feasible plan ends with `Plan: route to dynamic on its source  (plan ready)`. With destination coordination, it ends with `Plan: fence, group offsets to the destination, route to dynamic on its source  (plan ready)`.

The [conversion reference](../../../migration-assets/cutover/static-to-dynamic-conversion.md#conversion-checks) lists every refusal and its fix.

## Run the conversion

```bash
kcp migration cutover execute --migration-yaml migration.yaml
```

When it finishes, kcp prints `Route conversion completed: <metadata.name>`. Re-running a finished conversion prints the same line with `nothing to do: the route is already dynamic on its source domain`.

With source coordination, if a run stops before the route reaches the CR, nothing changed and you can fix the cause and re-run. With destination coordination, a run that stops after the fence leaves the fence on the route until you re-run the same manifest, and a failure before the convert unfences the route. If the route reaches the CR but kcp can't confirm it, kcp restores the static route. If the CR changed during the run, kcp stops without writing to the Gateway. A re-run reconciles from either shape, so the conversion finishes from wherever the route is.

## After the conversion

The route is dynamic and every topic is still routed to the source. Run a [dynamic migration](dynamic-migration.md) on it: the converted route passes that migration's route checks.

- Confirm clients reconnected and are producing and consuming through the Gateway.
- Re-running `kcp migration cutover execute --dry-run` reports nothing to do.
- With source coordination, consumer group coordination stays on the source until you finish the topic-based migration and run a [dynamic-to-static conversion](dynamic-to-static-conversion.md). With destination coordination, it is already on the destination, and the dynamic-to-static conversion needs no fence and no offset copy.

## Related content

- [Gateway migrations](overview.md)
- [Migrate with a dynamic route](dynamic-migration.md)
- [Convert a dynamic route to static](dynamic-to-static-conversion.md)
- [Static-to-dynamic route conversion settings in the migration manifest](../../../migration-assets/cutover/static-to-dynamic-conversion.md)
- [Migration manifest reference](../../../migration-assets/cutover/overview.md)
- [`kcp migration cutover execute`](../../../command-reference/migration/cutover/execute.md)
