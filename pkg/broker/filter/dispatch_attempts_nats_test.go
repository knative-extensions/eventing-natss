/*
Copyright 2026 The Knative Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package filter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"

	eventingduckv1 "knative.dev/eventing/pkg/apis/duck/v1"
	"knative.dev/eventing/pkg/kncloudevents"

	brokerutils "knative.dev/eventing-natss/pkg/broker/utils"
	natsTesting "knative.dev/eventing-natss/pkg/channel/jetstream/dispatcher/testing"
)

type dispatchLabels struct {
	result    string
	status    int64
	errorType string
}

func newDispatchCounter(t *testing.T) (metric.Int64Counter, sdkmetric.Reader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	counter, err := provider.Meter(otelScope).Int64Counter(dispatchAttemptsMetric)
	require.NoError(t, err)
	return counter, reader
}

// Subscriber redeliveries count separately. The dead letter sink counts once,
// with the final response after any internal retries.
func TestDispatchAttemptsCounter(t *testing.T) {
	tests := []struct {
		name                string
		subscriberResponses []int
		deadLetterResponses []int
		want                map[dispatchLabels]int64
	}{{
		name:                "subscriber redelivery and dead letter success after retry",
		subscriberResponses: []int{http.StatusServiceUnavailable, http.StatusBadRequest},
		deadLetterResponses: []int{http.StatusServiceUnavailable, http.StatusAccepted},
		want: map[dispatchLabels]int64{
			{"subscriber_retry", 503, "503"}:     1,
			{"subscriber_permanent", 400, "400"}: 1,
			{"dead_letter_success", 202, ""}:     1,
		},
	}, {
		name:                "subscriber retries exhausted and dead letter failure after retry",
		subscriberResponses: []int{http.StatusInternalServerError, http.StatusInternalServerError},
		deadLetterResponses: []int{http.StatusServiceUnavailable, http.StatusBadRequest},
		want: map[dispatchLabels]int64{
			{"subscriber_retry", 500, "500"}:    2,
			{"dead_letter_failure", 400, "400"}: 1,
		},
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := natsTesting.RunBasicJetstreamServer()
			defer natsTesting.ShutdownJSServerAndRemoveStorage(t, s)
			conn, js := natsTesting.JsClient(t, s)
			defer conn.Close()

			const namespace, brokerName, triggerName, triggerUID = "default", "attempts-broker", "attempts-trigger", "attempts-trigger-uid"
			setupStreamAndConsumer(t, js, namespace, brokerName, triggerUID)

			var subscriberCalls atomic.Int64
			subscriberServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.subscriberResponses[subscriberCalls.Add(1)-1])
			}))
			defer subscriberServer.Close()
			var deadLetterCalls atomic.Int64
			deadLetterServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.deadLetterResponses[deadLetterCalls.Add(1)-1])
			}))
			defer deadLetterServer.Close()

			cm := newConsumerManagerForTest(t, conn, js, &ConsumerManagerConfig{
				FetchBatchSize: 1,
				FetchTimeout:   20 * time.Millisecond,
				MaxConcurrency: 1,
			})
			defer cm.Close() //nolint:errcheck
			// NewConsumerManager reads the global meter provider; swap in a
			// counter backed by the local reader.
			counter, reader := newDispatchCounter(t)
			cm.dispatchAttempts = counter

			broker := makeTestBrokerForNats(namespace, brokerName)
			trigger := makeTriggerWithUID(namespace, triggerName, brokerName, triggerUID)
			subscriberURL, _ := apis.ParseURL(subscriberServer.URL)
			deadLetterURL, _ := apis.ParseURL(deadLetterServer.URL)
			retries := int32(len(tc.subscriberResponses) - 1)
			retryConfig, err := kncloudevents.RetryConfigFromDeliverySpec(eventingduckv1.DeliverySpec{Retry: &retries})
			require.NoError(t, err)
			noRetryConfig := kncloudevents.NoRetries()
			if err := cm.SubscribeTrigger(
				trigger,
				broker,
				duckv1.Addressable{URL: subscriberURL},
				nil,
				&duckv1.Addressable{URL: deadLetterURL},
				&retryConfig,
				&noRetryConfig,
			); err != nil {
				t.Fatalf("SubscribeTrigger: %v", err)
			}

			publishStructuredCE(t, js, brokerutils.BrokerPublishSubjectName(namespace, brokerName), "attempts-event")

			require.EventuallyWithT(t, func(c *assert.CollectT) {
				assert.Equal(c, tc.want, collectDispatchAttempts(c, reader, namespace, triggerName))
			}, 10*time.Second, 50*time.Millisecond)
			require.Equal(t, int64(len(tc.deadLetterResponses)), deadLetterCalls.Load())
		})
	}
}

func TestSubscriberDispatchAttempts(t *testing.T) {
	tests := []struct {
		name string
		path string
		want map[dispatchLabels]int64
	}{{
		name: "success",
		path: "/accepted",
		want: map[dispatchLabels]int64{{"subscriber_success", 202, ""}: 1},
	}, {
		name: "HTTP 408 is a response",
		path: "/request-timeout",
		want: map[dispatchLabels]int64{{"subscriber_retry", 408, "408"}: 1},
	}, {
		name: "body read failure preserves the received status",
		path: "/truncated",
		want: map[dispatchLabels]int64{{"subscriber_success", 200, ""}: 1},
	}, {
		name: "connection refused",
		path: "/refused",
		want: map[dispatchLabels]int64{{"subscriber_retry", 0, "connection_error"}: 1},
	}, {
		name: "deadline before response",
		path: "/timeout",
		want: map[dispatchLabels]int64{{"subscriber_timeout", 0, "timeout"}: 1},
	}, {
		name: "shutdown during dispatch",
		path: "/cancel",
		want: map[dispatchLabels]int64{},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requestCtx, stop := context.WithTimeout(logCtx(), time.Second)
			defer stop()
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/accepted":
					w.WriteHeader(http.StatusAccepted)
				case "/request-timeout":
					w.WriteHeader(http.StatusRequestTimeout)
				case "/truncated":
					w.Header().Set("Content-Length", "100")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("short"))
				case "/cancel":
					stop()
					<-release
				case "/timeout":
					<-release
				}
			}))
			defer server.Close()
			defer close(release)
			if tc.path == "/refused" {
				server.Close()
			}
			h := newTestHandler(t, requestCtx, server.URL+tc.path, "")
			counter, reader := newDispatchCounter(t)
			h.dispatchAttempts = counter
			h.HandleMessage(requestCtx, makeStructuredCEMsg("test.type", "test/source", "event"))
			require.Equal(t, tc.want, collectDispatchAttempts(t, reader, "default", "test-trigger"))
		})
	}
}

func TestSubscriberRequestSetupFailure(t *testing.T) {
	ctx := logCtx()
	counter, reader := newDispatchCounter(t)
	// The invalid port makes http.NewRequest fail before CheckRetry runs.
	subscriber := duckv1.Addressable{URL: &apis.URL{Scheme: "http", Host: "127.0.0.1:invalid"}}
	h, err := NewTriggerHandler(ctx, makeTrigger("default", "test-trigger", ""), subscriber,
		nil, nil, nil, nil, newTestDispatcher(ctx), nil, nil, nil, counter)
	require.NoError(t, err)
	h.HandleMessage(ctx, makeStructuredCEMsg("test.type", "test/source", "event"))
	require.Equal(t, map[dispatchLabels]int64{{"subscriber_permanent", 0, "request_error"}: 1},
		collectDispatchAttempts(t, reader, "default", "test-trigger"))
}

func TestDeadLetterCancellationDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(logCtx())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	h := newTestHandler(t, ctx, server.URL, "")
	counter, reader := newDispatchCounter(t)
	h.dispatchAttempts = counter
	cfg := defaultRetry
	cfg.Backoff = func(int, *http.Response) time.Duration {
		cancel()
		return time.Second
	}
	retry, attempt := h.startDispatchAttempt(ctx, &cfg)
	event := cloudevents.NewEvent()
	event.SetID("event")
	event.SetType("test.type")
	event.SetSource("test/source")
	url, err := apis.ParseURL(server.URL)
	require.NoError(t, err)
	_, err = h.dispatcher.SendEvent(ctx, event, duckv1.Addressable{URL: url}, kncloudevents.WithRetryConfig(retry))
	require.ErrorIs(t, err, context.Canceled)
	h.recordDispatchAttempt(ctx, attempt, "dead_letter_failure", err)
	require.Equal(t, map[dispatchLabels]int64{{"dead_letter_failure", 0, "canceled"}: 1},
		collectDispatchAttempts(t, reader, "default", "test-trigger"))
}

func collectDispatchAttempts(c require.TestingT, reader sdkmetric.Reader, namespace, triggerName string) map[dispatchLabels]int64 {
	var rm metricdata.ResourceMetrics
	require.NoError(c, reader.Collect(context.Background(), &rm))
	got := map[dispatchLabels]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != dispatchAttemptsMetric {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.Truef(c, ok, "dispatch attempts data = %T, want metricdata.Sum[int64]", m.Data)
			for _, dp := range sum.DataPoints {
				name, _ := dp.Attributes.Value("kn.trigger.name")
				ns, _ := dp.Attributes.Value("kn.trigger.namespace")
				if name.AsString() != triggerName || ns.AsString() != namespace {
					continue
				}
				result, _ := dp.Attributes.Value("kn.eventing.delivery.result")
				labels := dispatchLabels{result: result.AsString()}
				if status, ok := dp.Attributes.Value("http.response.status_code"); ok {
					labels.status = status.AsInt64()
					require.Positive(c, labels.status, "omit the HTTP status when there is no response")
				}
				if errorType, ok := dp.Attributes.Value("error.type"); ok {
					labels.errorType = errorType.AsString()
					require.NotEmpty(c, labels.errorType)
				}
				got[labels] += dp.Value
			}
		}
	}
	return got
}
