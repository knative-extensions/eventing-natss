# Metrics

Follow the instructions on Knative eventing to
[access Prometheus metrics](https://github.com/knative/eventing/blob/master/docs/metrics.md#access-metrics).
Then do the following to access NATS Streaming metrics.

## Add NatssChannel scrape jobs in the Prometheus config map

Edit the config map **prometheus-scrape-config**:

```bash
kubectl edit cm -n knative-monitoring prometheus-scrape-config
```

Add the following job entries under
**data**.**prometheus.yml**.**scrape_configs**:

```yaml
# natsschannel_controller
- job_name: natsschannel_controller
  scrape_interval: 3s
  scrape_timeout: 3s
  kubernetes_sd_configs:
    - role: pod
  relabel_configs:
    # Scrape only the the targets matching the following metadata
    - source_labels:
        [
          __meta_kubernetes_namespace,
          __meta_kubernetes_pod_label_messaging_knative_dev_role,
          __meta_kubernetes_pod_label_messaging_knative_dev_channel,
          __meta_kubernetes_pod_container_port_name,
        ]
      action: keep
      regex: knative-eventing;controller;natss-channel;metrics
    # Rename metadata labels to be reader friendly
    - source_labels: [__meta_kubernetes_namespace]
      target_label: namespace
    - source_labels: [__meta_kubernetes_pod_name]
      target_label: pod
    - source_labels: [__meta_kubernetes_service_name]
      target_label: service

# natsschannel_dispatcher
- job_name: natsschannel_dispatcher
  scrape_interval: 3s
  scrape_timeout: 3s
  kubernetes_sd_configs:
    - role: pod
  relabel_configs:
    # Scrape only the the targets matching the following metadata
    - source_labels:
        [
          __meta_kubernetes_namespace,
          __meta_kubernetes_pod_label_messaging_knative_dev_role,
          __meta_kubernetes_pod_label_messaging_knative_dev_channel,
          __meta_kubernetes_pod_container_port_name,
        ]
      action: keep
      regex: knative-eventing;dispatcher;natss-channel;metrics
    # Rename metadata labels to be reader friendly
    - source_labels: [__meta_kubernetes_namespace]
      target_label: namespace
    - source_labels: [__meta_kubernetes_pod_name]
      target_label: pod
    - source_labels: [__meta_kubernetes_service_name]
      target_label: service
```

## Restart Prometheus pods to pick up this new config map changes

```bash
kubectl delete pods -n knative-monitoring prometheus-system-0 prometheus-system-1
```

## Check Prometheus jobs

Do a port-forward to access Prometheus targets endpoint:

```bash
kubectl port-forward -n knative-monitoring \
   $(kubectl get pods -n knative-monitoring \
   --selector=app=prometheus --output=jsonpath="{.items[0].metadata.name}") \
   9090
```

Access Prometheus targets endpoint
[http://localhost:9090/targets](http://localhost:9090/targets). Both the
**natsschannel_controller** and **natsschannel_dispatcher** jobs should be up.

## Check NatssChannel controller metrics

Do a port-forward to access NatssChannel controller metrics endpoint:

```bash
kubectl port-forward -n knative-eventing \
   $(kubectl get pods -n knative-eventing \
   --selector='messaging.knative.dev/channel=natss-channel,messaging.knative.dev/role=controller' -o=jsonpath='{.items[0].metadata.name}') \
   9091:9090
```

Create a test NatssChannel:

```bash
cat << EOF | kubectl apply -f -
apiVersion: messaging.knative.dev/v1beta1
kind: NatssChannel
metadata:
  name: my-test-channel
  namespace: default
EOF
```

Access NatssChannel controller metrics
[http://localhost:9091/metrics](http://localhost:9091/metrics).

## Broker filter delivery attempts

Use `kn.eventing.broker.filter.dispatch.attempts` (unit `{attempt}`) to track
delivery failures by Trigger. Prometheus exposes the counter as
`kn_eventing_broker_filter_dispatch_attempts_total`.

Each subscriber attempt counts separately, including JetStream redeliveries.
The filter skips subscriber requests canceled during shutdown. A dead letter
delivery counts once, using the final outcome after any internal retries.

| Label                                     | Value                                                                                                                                                                                          |
| ----------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `kn_trigger_namespace`, `kn_trigger_name` | The Trigger that sent the request                                                                                                                                                              |
| `kn_eventing_delivery_result`             | `subscriber_success`, `subscriber_retry`, `subscriber_permanent`, `subscriber_timeout`, `dead_letter_success`, or `dead_letter_failure`                                                        |
| `http_response_status_code`               | The HTTP status received from the subscriber or dead letter sink. Omitted when no response was received                                                                                        |
| `error_type`                              | The HTTP error code as a string (for example, `503`), `timeout`, `connection_error`, `request_error` (request setup failed), or `canceled` (dead letter delivery canceled). Omitted on success |

An HTTP 408 response has `http_response_status_code="408"` and
`error_type="408"`. If the deadline expires before a response arrives,
the filter records `error_type="timeout"` and omits `http_response_status_code`.

This query groups failed dead letter deliveries by Trigger and cause over
the last five minutes.

```promql
sum by (kn_trigger_namespace, kn_trigger_name, error_type) (
  increase(kn_eventing_broker_filter_dispatch_attempts_total{kn_eventing_delivery_result="dead_letter_failure"}[5m])
)
```
