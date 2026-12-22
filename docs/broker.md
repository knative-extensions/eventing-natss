# NATS JetStream Broker

This document describes the NATS JetStream Broker implementation for Knative Eventing.

## Overview

The NATS JetStream Broker is a Knative Eventing Broker implementation backed by NATS JetStream. It provides:

- **Durable message storage** - Events are persisted in JetStream streams
- **At-least-once delivery** - Events are redelivered until acknowledged
- **Trigger filtering** - Filter events using CloudEvents attributes
- **Dead letter sink support** - Failed events can be sent to a dead letter sink
- **Configurable retry policies** - Configure backoff and retry behavior

## Components

The NATS JetStream Broker has three components:

### Broker controller

The `natsjetstream-broker-controller` Deployment reconciles `Broker` resources
that use the `NatsJetStreamBroker` class and creates JetStream streams for event
storage.

### Filter

For each Broker that has at least one Trigger, the controller creates a
`<broker-name>-broker-filter` Deployment. The filter:

- Consumes events from JetStream streams
- Applies trigger filters to events
- Dispatches matching events to subscriber endpoints
- Handles retries and dead letter sinks

### Ingress

The shared `nats-broker-ingress` Deployment receives events over HTTP and
publishes them to JetStream streams for all NATS JetStream Brokers in the
cluster.
The shared ingress uses a HorizontalPodAutoscaler and requires the Kubernetes
resource metrics API.

## Install the NATS JetStream Broker

Before you install the NATS JetStream Broker, you must have:

- Knative Eventing installed
- [`ko`](https://ko.build/install/) installed

From the root directory of this repository:

1. Install NATS JetStream by running the command:

   ```bash
   kubectl apply -f ./config/mtbroker/natsjsm.yaml
   ```

1. Install the Broker controller and data plane by running the command:

   ```bash
   ko apply -f ./config/broker
   ```

## Usage

### Creating a Broker

```yaml
apiVersion: eventing.knative.dev/v1
kind: Broker
metadata:
  name: my-broker
  namespace: default
  annotations:
    eventing.knative.dev/broker.class: NatsJetStreamBroker
spec:
  delivery:
    retry: 3
    backoffPolicy: exponential
    backoffDelay: PT1S
```

### Creating Triggers

Triggers subscribe to events from the broker and deliver them to subscribers.

#### Basic Trigger (no filter - receives all events)

```yaml
apiVersion: eventing.knative.dev/v1
kind: Trigger
metadata:
  name: my-trigger
  namespace: default
spec:
  broker: my-broker
  subscriber:
    ref:
      apiVersion: v1
      kind: Service
      name: my-service
```

#### Trigger with Legacy Attributes Filter

The legacy filter uses the `filter.attributes` field to match CloudEvents attributes:

```yaml
apiVersion: eventing.knative.dev/v1
kind: Trigger
metadata:
  name: order-created-trigger
  namespace: default
spec:
  broker: my-broker
  filter:
    attributes:
      type: com.example.order.created
      source: /orders
  subscriber:
    ref:
      apiVersion: v1
      kind: Service
      name: order-processor
```

#### Trigger with New Subscriptions API Filters

The new `filters` field (plural) supports more advanced filtering using the CloudEvents Subscriptions API:

**Exact Match:**

```yaml
apiVersion: eventing.knative.dev/v1
kind: Trigger
metadata:
  name: exact-filter-trigger
spec:
  broker: my-broker
  filters:
    - exact:
        type: com.example.order.created
  subscriber:
    ref:
      apiVersion: v1
      kind: Service
      name: order-processor
```

### Dead Letter Sink

Configure a dead letter sink to receive events that fail delivery after all retries, or that the subscriber rejects with a non-retriable response (see [Retry Behavior](#retry-behavior)):

```yaml
apiVersion: eventing.knative.dev/v1
kind: Trigger
metadata:
  name: trigger-with-dls
spec:
  broker: my-broker
  subscriber:
    ref:
      apiVersion: v1
      kind: Service
      name: my-service
  delivery:
    deadLetterSink:
      ref:
        apiVersion: v1
        kind: Service
        name: dead-letter-service
    retry: 6
    backoffPolicy: exponential
    backoffDelay: PT1S
    backoffMax: PT4S
    retryAfterMax: PT6S
```

### Delivery retry limits

The Trigger owner uses these fields to keep retry delays bounded when
`my-service` is unavailable. With the example above, the normal exponential
delays calculated by the Broker filter are `1s`, `2s`, `4s`, `4s`, `4s`, and
`4s`.

| Field           | Delay it limits                                                   | When it applies            | Example result                                     |
| --------------- | ----------------------------------------------------------------- | -------------------------- | -------------------------------------------------- |
| `backoffMax`    | The delay calculated from `backoffDelay` and `backoffPolicy`      | Every normal retry         | `PT4S` stops the exponential sequence at 4 seconds |
| `retryAfterMax` | A delay requested by a subscriber's `Retry-After` response header | HTTP 429 and 503 responses | `PT6S` reduces `Retry-After: 10` to 6 seconds      |

For a 429 or 503 response, the Broker uses the larger of the normal backoff and
the capped `Retry-After` value. These fields limit the delay requested from
JetStream; scheduling and processing load can cause the next delivery to occur
later.

Cluster operators must enable both experimental fields in the Knative Eventing
`config-features` ConfigMap before Trigger or Broker owners use this example:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: config-features
  namespace: knative-eventing
data:
  delivery-backoff-max: enabled
  delivery-retryafter: enabled
```

## Configuration

### Configure NATS authentication and TLS

The Broker controller, Trigger controller, ingress, and generated filters use
the `eventing-nats` entry in `knative-eventing/config-nats-broker`. Filters
receive the controller's startup snapshot and read the referenced Secrets
from `knative-eventing`. The controller copies the URL and Secret references
into each filter Deployment in the Broker namespace. Keep credentials out
of the URL. Use `auth.credentialFile.secret` for NATS credentials.

The filter runs as `natsjetstream-broker-dataplane` in the Broker namespace.
The packaged ClusterRole grants this account cluster-wide Secret access.
Only allow trusted workloads to use it.

This example uses a NATS credential file, a client certificate for mTLS, and
a custom root CA.

```yaml
data:
  eventing-nats: |
    url: tls://nats.nats-io.svc.cluster.local:4222
    auth:
      credentialFile:
        secret:
          name: nats-credentials
          key: nats.creds
      tls:
        secret:
          name: nats-client-tls
    tls:
      secret:
        name: nats-root-ca
    connOpts:
      retryOnFailedConnect: true
      maxReconnects: 5
      reconnectWaitMilliseconds: 2000
      reconnectJitterMilliseconds: 100
      reconnectJitterTLSMilliseconds: 1000
```

The example keeps the retry settings shipped with the Broker. Generated
filters now use the same five attempts per server as the controllers and
ingress. Previously they used the NATS client's default of 60. Each retry
round waits two seconds plus up to 100 ms of jitter (one second for TLS).
Ingress returns HTTP 503 on `/readyz` while disconnected. If the filter
runs out of retries, its liveness probe fails. With the generated probe
settings, three failures ten seconds apart trigger a restart. Delivery on
that replica can pause for another 20 to 30 seconds before restart begins.

`retryOnFailedConnect` controls retries on initial connection. The other
options apply to reconnects even when this flag is false. Omitted values use
the NATS client defaults. Set `maxReconnects` to `-1` for unlimited attempts
or `0` to drop a disconnected server from the pool. Other servers in the
pool can still be tried. Repeated authorization failures can close the
connection even with unlimited attempts.

Use a Secret of type `kubernetes.io/tls` with `tls.crt` and `tls.key` for
`auth.tls.secret`. The root CA Secret uses `ca.crt`. Configuring either
a client certificate or a custom CA requires a TLS connection, even with
a `nats://` URL. A missing Secret or key stops the filter from connecting.
The filter never retries a failed snapshot using `NATS_URL` alone.

You can also provide a base64-encoded PEM bundle in `tls.caBundle`. Use
`tls.secret` for large bundles. The controller reports `NATSConfigTooLarge`
on the Broker when the full `NATS_CONFIG` environment entry exceeds 128 KiB.

Connection configuration and credentials are loaded at process startup. After
changing the ConfigMap, restart the Broker controller and ingress; the restarted
controller updates generated filter Pods with the same snapshot. After rotating
a referenced Secret, restart those two system Deployments and every generated
filter Deployment so all NATS clients move to the new credential revision
together.

### Filter Environment Variables

These variables set the **broker-wide defaults** for the filter deployment. All triggers in the same broker share these defaults unless they override them with per-trigger annotations (see below).

| Variable                    | Description                                                         | Default                              |
| --------------------------- | ------------------------------------------------------------------- | ------------------------------------ |
| `NATS_CONFIG`               | NATS connection configuration that takes precedence over `NATS_URL` | Set on generated filters             |
| `NATS_URL`                  | Legacy fallback. An empty value selects the default NATS Service.  | Required when `NATS_CONFIG` is unset |
| `POD_NAME`                  | Pod name for identification                                         | Required                             |
| `CONTAINER_NAME`            | Container name for identification                                   | Required                             |
| `CONSUMER_FETCH_BATCH_SIZE` | Number of messages to fetch per batch                               | `10`                                 |
| `CONSUMER_FETCH_TIMEOUT`    | How long a fetch waits for messages before returning empty          | `200ms`                              |
| `CONSUMER_MAX_CONCURRENCY`  | Maximum concurrent in-flight HTTP dispatches per trigger            | `20`                                 |

### Configuring a Broker with a NatsJetStreamBrokerConfig

To configure a Broker, create a `NatsJetStreamBrokerConfig` resource and
reference it from the Broker's `spec.config`.
Its `spec` covers the JetStream `stream` settings and the `filter` deployment.
Use `spec.filter.env` to set consumer options for this Broker. The controller
ignores entries named `NATS_CONFIG`, `NATS_URL`, or `SYSTEM_NAMESPACE` and
reports a `FilterEnvIgnored` warning on the Broker. The filter uses the
controller's NATS settings and Secret namespace.

```yaml
apiVersion: eventing.knative.dev/v1alpha1
kind: NatsJetStreamBrokerConfig
metadata:
  name: my-broker-config
  namespace: default
spec:
  filter:
    replicas: 2
    env:
      - name: CONSUMER_FETCH_BATCH_SIZE
        value: "50"
      - name: CONSUMER_FETCH_TIMEOUT
        value: "1s"
      - name: CONSUMER_MAX_CONCURRENCY
        value: "40"
  stream:
    replicas: 3
---
apiVersion: eventing.knative.dev/v1
kind: Broker
metadata:
  name: my-broker
  namespace: default
  annotations:
    eventing.knative.dev/broker.class: NatsJetStreamBroker
spec:
  config:
    apiVersion: eventing.knative.dev/v1alpha1
    kind: NatsJetStreamBrokerConfig
    name: my-broker-config
```

`spec.config.namespace` defaults to the Broker's namespace. Knative Eventing
prevents changing `spec.config` after the Broker is created; the referenced
`NatsJetStreamBrokerConfig` itself can be updated.

`filter.labels` and `filter.podLabels` can add custom labels to the Deployment
and Pods. The required `eventing.knative.dev/broker` and
`eventing.knative.dev/role` labels take precedence over conflicting custom
labels so that the Deployment and Service selectors continue to match the Pods.

The controller applies `stream` settings when it creates the JetStream stream
and updates an existing stream in place, instead of recreating it, when they
change. Lowering a limit such as `maxBytes`, `maxMsgs`, or `maxAge` discards the
stored messages beyond the new limit. If JetStream rejects a change, such as a
different `storage` type, the Broker's ingress is marked not ready with the
error.

### Namespace and Cluster Defaults

Cluster operators can share a `NatsJetStreamBrokerConfig` across Brokers and
select a different resource for a particular namespace. The stream and filter
settings live in these CRs, where the same Kubernetes validation applies as for
an explicitly referenced configuration:

```yaml
apiVersion: eventing.knative.dev/v1alpha1
kind: NatsJetStreamBrokerConfig
metadata:
  name: natsjetstream-default
  namespace: knative-eventing
spec:
  stream:
    replicas: 3
  filter:
    replicas: 2
---
apiVersion: eventing.knative.dev/v1alpha1
kind: NatsJetStreamBrokerConfig
metadata:
  name: natsjetstream-default
  namespace: orders
spec:
  stream:
    replicas: 1
  filter:
    replicas: 1
```

Knative Eventing's `knative-eventing/config-br-defaults` ConfigMap selects the
CR references through `brokerClasses.NatsJetStreamBroker`. Its
`default-br-config` key holds the following. `MTChannelBasedBroker` stays the
default class here; keep your existing entries and add the NATS ones next to
them.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: config-br-defaults
  namespace: knative-eventing
data:
  default-br-config: |
    clusterDefault:
      brokerClass: MTChannelBasedBroker
      apiVersion: v1
      kind: ConfigMap
      name: config-br-default-channel
      namespace: knative-eventing
      brokerClasses:
        NatsJetStreamBroker:
          apiVersion: eventing.knative.dev/v1alpha1
          kind: NatsJetStreamBrokerConfig
          name: natsjetstream-default
          namespace: knative-eventing
    namespaceDefaults:
      orders:
        brokerClasses:
          NatsJetStreamBroker:
            apiVersion: eventing.knative.dev/v1alpha1
            kind: NatsJetStreamBrokerConfig
            name: natsjetstream-default
            namespace: orders
```

A Broker with `eventing.knative.dev/broker.class: NatsJetStreamBroker` can
omit `spec.config`. Knative's webhook fills it from these defaults when the
Broker is created:

| Broker                                                           | Selected configuration                             |
| ---------------------------------------------------------------- | -------------------------------------------------- |
| NATS Broker in `orders`, with no explicit `spec.config`          | `orders/natsjetstream-default`                     |
| NATS Broker in another namespace, with no explicit `spec.config` | `knative-eventing/natsjetstream-default`           |
| NATS Broker with an explicit `spec.config`                       | The explicitly referenced CR                       |
| `MTChannelBasedBroker`, with no explicit `spec.config`           | Its existing `config-br-default-channel` reference |

Changing `config-br-defaults` selects a different reference for new Brokers.
Existing Brokers keep their selected reference. Updating a referenced CR
reconciles the Brokers that use it; deleting it reports `ConfigLoadFailed`
until that CR exists again. Cross-namespace references require
`disallowDifferentNamespaceConfig` to be unset or `false` at both the namespace
and cluster levels.

### Legacy Configuration Compatibility

Existing Brokers can continue using the inline JSON annotation
`natsjetstream.eventing.knative.dev/config` and the
`natsjetstream-broker-config` defaults ConfigMap in the Broker's namespace.
Both formats are deprecated. The controller emits `LegacyConfigDeprecated`
for a non-empty annotation and `LegacyDefaultsConfigDeprecated` when it
successfully reads a non-empty legacy defaults ConfigMap. New configurations
use the CR references described above.

| Broker configuration                                                                                  | Configuration used                                                                                                                          |
| ----------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------- |
| `spec.config` references a `NatsJetStreamBrokerConfig`, explicitly or through Knative defaults        | That resource's entire `spec`; defaults and the legacy annotation are not merged into it                                                    |
| `spec.config` is omitted or references a `v1/ConfigMap`, and the legacy annotation is non-empty       | The annotation's entire JSON configuration; defaults are not merged into it                                                                 |
| `spec.config` is omitted or references a `v1/ConfigMap`, and the legacy annotation is absent or empty | The Broker namespace's `natsjetstream-broker-config` ConfigMap: matching `namespaceDefaults`, then `clusterDefault`, then built-in defaults |
| `spec.config` references another kind or API version                                                  | `ConfigLoadFailed`                                                                                                                          |
| The referenced `NatsJetStreamBrokerConfig` does not exist                                             | `ConfigLoadFailed`                                                                                                                          |
| The legacy annotation contains invalid JSON and no new CR is referenced                               | `ConfigLoadFailed`                                                                                                                          |

Knative's webhook can supply a `v1/ConfigMap` reference even for a
`NatsJetStreamBroker`. The controller does not read NATS settings from that
reference. When it uses broker defaults instead, it emits a
`ConfigMapReferenceIgnored` warning naming the ignored reference and the
`natsjetstream-broker-config` ConfigMap it uses for defaults. This applies to
explicit ConfigMap references as well as webhook defaults.

### Per-Trigger Configuration

Each trigger can override the broker-wide defaults via annotations. This lets individual triggers with different throughput or latency requirements coexist in the same broker without affecting each other.

| Annotation                                            | Description                                                                   | Default                     |
| ----------------------------------------------------- | ----------------------------------------------------------------------------- | --------------------------- |
| `natsjetstream.eventing.knative.dev/fetch-batch-size` | Messages fetched per pull request                                             | `CONSUMER_FETCH_BATCH_SIZE` |
| `natsjetstream.eventing.knative.dev/fetch-timeout`    | Wait time per fetch when no messages arrive (Go duration, e.g. `200ms`, `1s`) | `CONSUMER_FETCH_TIMEOUT`    |
| `natsjetstream.eventing.knative.dev/max-concurrency`  | Maximum concurrent in-flight HTTP dispatches for this trigger                 | `CONSUMER_MAX_CONCURRENCY`  |

```yaml
apiVersion: eventing.knative.dev/v1
kind: Trigger
metadata:
  name: high-throughput-trigger
  annotations:
    natsjetstream.eventing.knative.dev/fetch-batch-size: "100"
    natsjetstream.eventing.knative.dev/fetch-timeout: "1s"
    natsjetstream.eventing.knative.dev/max-concurrency: "50"
spec:
  broker: my-broker
  subscriber:
    ref:
      apiVersion: v1
      kind: Service
      name: analytics-service
```

### Backpressure and Concurrency Model

The filter dispatches messages concurrently using a per-trigger counting semaphore controlled by `max-concurrency`. The semaphore is acquired **before** fetching each message's dispatch goroutine, so when all slots are occupied the fetch loop stalls and new messages remain in the JetStream stream with their AckWait clocks not yet running. This prevents unbounded goroutine growth and avoids the AckWait expiry / duplicate-delivery problem that arises when messages are fetched faster than they can be processed.

Each subscriber request uses `spec.delivery.timeout`, or 30 seconds when unset. A request that times out counts as a retriable failure. The consumer's `AckWait` is the request timeout plus 10 seconds, leaving time to settle the message before JetStream redelivers it. AckWait provides a fallback when the filter stops before acknowledging or rejecting a message. Before forwarding a reply or sending to a dead letter sink, the filter extends AckWait to allow that request to finish.

Slow triggers affect only their own semaphore — they cannot starve or delay other triggers sharing the same filter pod.

### Tuning Guidelines

| Scenario           | Batch Size | Fetch Timeout | Max Concurrency | Use Case                             |
| ------------------ | ---------- | ------------- | --------------- | ------------------------------------ |
| High Throughput    | 50–100     | 1–2s          | 50–100          | Batch processing, analytics          |
| Low Latency        | 1–5        | 100ms         | 10–20           | Real-time notifications              |
| Slow Subscriber    | 5–10       | 200ms         | 2–5             | Rate-limited or expensive downstream |
| Balanced (default) | 10         | 200ms         | 20              | General purpose                      |

The fetch loop caps each pull request to the number of free semaphore slots, so a batch is never larger than the available dispatch capacity. This means `max-concurrency` and `fetch-batch-size` can be tuned independently — there is no requirement for one to be larger than the other.

## Architecture

```
                                    ┌─────────────────────┐
                                    │   Event Producer    │
                                    └──────────┬──────────┘
                                               │
                                               ▼
┌──────────────────────────────────────────────────────────────────────────┐
│                            Broker                                         │
│  ┌─────────────────┐    ┌─────────────────┐    ┌─────────────────────┐   │
│  │     Ingress     │───▶│ JetStream Stream │◀───│       Filter        │   │
│  │  (HTTP Server)  │    │   (Persistence)  │    │ (Consumer Manager)  │   │
│  └─────────────────┘    └─────────────────┘    └─────────┬───────────┘   │
└──────────────────────────────────────────────────────────┼───────────────┘
                                                           │
                         ┌─────────────────────────────────┼─────────────────┐
                         │                                 │                 │
                         ▼                                 ▼                 ▼
              ┌─────────────────┐             ┌─────────────────┐   ┌───────────────┐
              │   Trigger A     │             │   Trigger B     │   │   Trigger C   │
              │ (type=created)  │             │ (type=updated)  │   │ (no filter)   │
              └────────┬────────┘             └────────┬────────┘   └───────┬───────┘
                       │                               │                    │
                       ▼                               ▼                    ▼
              ┌─────────────────┐             ┌─────────────────┐   ┌───────────────┐
              │   Subscriber A  │             │   Subscriber B  │   │  Subscriber C │
              └─────────────────┘             └─────────────────┘   └───────────────┘
```

## Retry Behavior

A subscriber request that exceeds `spec.delivery.timeout` follows the same retry count and backoff as a retriable HTTP error. Its final failed attempt is sent to the dead letter sink if configured, then acknowledged. When `retry` is unset, a timed-out request is not retried, matching other retriable failures.

When a subscriber returns an error or times out:

1. **5xx errors, 404, 408, 409, 429**: Message is redelivered with backoff, as the [Knative Eventing data plane specification](https://github.com/knative/specs/blob/main/specs/eventing/data-plane.md#event-acknowledgement-and-delivery-retry) defines
2. **Other non-2xx responses, such as 400, 403, and 413**: Message is terminated without retrying; if a dead letter sink is configured, the event is sent there first
3. **Network errors**: Message is redelivered with backoff

After all retries are exhausted, if a dead letter sink is configured, the event is sent there before being acknowledged.

## Troubleshooting

### Events not being delivered

1. Check that the trigger filter matches the event attributes
2. Verify the subscriber service is running and accessible
3. Check the filter Pod logs by running the command:

   ```bash
   kubectl logs -l eventing.knative.dev/role=filter -n <namespace>
   ```

### High latency or low throughput

1. Increase `CONSUMER_FETCH_BATCH_SIZE` (or the trigger annotation) to fetch more messages per round-trip
2. Increase `CONSUMER_MAX_CONCURRENCY` (or the trigger annotation) to allow more concurrent dispatches
3. Check NATS server health and connection

### Duplicate message delivery

Delivery is at least once: a subscriber can receive an event again if the filter stops after sending it but before acknowledging it. A timed-out subscriber request may also have been processed before the connection was closed. Subscribers should handle duplicate event IDs safely. If requests frequently time out, review `spec.delivery.timeout` and subscriber latency.

### Events going to dead letter sink

1. Check subscriber logs and response codes: non-retriable responses (see [Retry Behavior](#retry-behavior)) are dead-lettered on the delivery that receives them, without waiting for the remaining retries
2. Verify subscriber endpoint is correct
3. Review retry configuration
