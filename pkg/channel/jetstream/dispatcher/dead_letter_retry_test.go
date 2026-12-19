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

package dispatcher

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cejs "github.com/cloudevents/sdk-go/protocol/nats_jetstream/v2"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"knative.dev/eventing-natss/pkg/apis/messaging/v1alpha1"
	dispatchertesting "knative.dev/eventing-natss/pkg/channel/jetstream/dispatcher/testing"
	jsutils "knative.dev/eventing-natss/pkg/channel/jetstream/utils"
	"knative.dev/eventing/pkg/channel"
	"knative.dev/eventing/pkg/channel/fanout"
	"knative.dev/eventing/pkg/eventingtls"
	"knative.dev/eventing/pkg/kncloudevents"
	"knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	"knative.dev/pkg/logging"
)

func newDeliveryTestDispatcher(js nats.JetStreamContext, consumerName string) *Dispatcher {
	d := newTestDispatcher(js)
	d.dispatcher = kncloudevents.NewDispatcher(eventingtls.ClientConfig{}, nil)
	d.consumerNameFunc = func(string) string { return consumerName }
	d.consumerSubjectFunc = func(string, string, string) string { return "deliver" }
	return d
}

func TestPushTimeoutReleasesOnlyDeliverySlot(t *testing.T) {
	server := dispatchertesting.RunBasicJetstreamServer()
	defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, server)
	conn, js := dispatchertesting.JsClient(t, server)
	defer conn.Close()
	_, err := js.AddStream(&nats.StreamConfig{Name: "ORDERS", Subjects: []string{"orders"}, Storage: nats.MemoryStorage})
	require.NoError(t, err)

	release := make(chan struct{})
	received := make(chan string, 2)
	subscriber := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		id := r.Header.Get("Ce-Id")
		received <- id
		if id == "first" {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer subscriber.Close()
	defer close(release)
	deadLetters := make(chan string, 2)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadLetters <- r.Header.Get("Ce-Id")
		w.WriteHeader(http.StatusAccepted)
	}))
	defer sink.Close()

	sub := Subscription{UID: "worker"}
	sub.Subscriber.URL, err = apis.ParseURL(subscriber.URL)
	require.NoError(t, err)
	sinkURL, err := apis.ParseURL(sink.URL)
	require.NoError(t, err)
	sub.DeadLetter = &duckv1.Addressable{URL: sinkURL}
	cfg := ChannelConfig{StreamName: "ORDERS", Subscriptions: []Subscription{sub},
		ConsumerConfigTemplate: &v1alpha1.ConsumerConfigTemplate{
			ConsumerType:  v1alpha1.PushConsumerType,
			AckWait:       metav1.Duration{Duration: 150 * time.Millisecond},
			MaxAckPending: 1,
		},
	}
	d := newDeliveryTestDispatcher(js, "worker")
	ctx := logging.WithLogger(t.Context(), zap.NewNop().Sugar())
	require.NoError(t, d.ReconcileConsumers(ctx, cfg, true))
	defer d.consumers[sub.UID].Close() //nolint:errcheck
	for _, id := range []string{"first", "second"} {
		_, err := js.Publish("orders", []byte(`{"specversion":"1.0","type":"order","source":"/orders","id":"`+id+`"}`))
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool {
		info, err := js.ConsumerInfo("ORDERS", "worker")
		return err == nil && info.AckFloor.Stream == 2
	}, 3*time.Second, 10*time.Millisecond)
	require.Len(t, received, 2)
	require.Equal(t, "first", <-received)
	require.Equal(t, "second", <-received)
	require.Len(t, deadLetters, 1)
	require.Equal(t, "first", <-deadLetters)
}

func TestSubscriberRetryLimitAfterRejectedDeadLetterRemoval(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retry     *kncloudevents.RetryConfig
		wantCalls int32
	}{
		{name: "retry=0", retry: &kncloudevents.RetryConfig{RetryMax: 0}, wantCalls: 1},
		{name: "retry=2", retry: &kncloudevents.RetryConfig{RetryMax: 2}, wantCalls: 3},
		{name: "unset retry allows redelivery until success", wantCalls: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := dispatchertesting.RunBasicJetstreamServer()
			defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, server)
			conn, js := dispatchertesting.JsClient(t, server)
			defer conn.Close()
			_, err := js.AddStream(&nats.StreamConfig{Name: "ORDERS", Subjects: []string{"orders"}, Storage: nats.MemoryStorage})
			require.NoError(t, err)

			var calls atomic.Int32
			subscriber := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/sink" {
					t.Error("event sent to removed dead letter sink")
					w.WriteHeader(http.StatusAccepted)
					return
				}
				// Only the subscription without a retry limit should reach success.
				if calls.Add(1) > 3 {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer subscriber.Close()

			sub := Subscription{UID: "worker"}
			sub.RetryConfig = tc.retry
			sub.Subscriber.URL, err = apis.ParseURL(subscriber.URL)
			require.NoError(t, err)
			sinkURL, err := apis.ParseURL(subscriber.URL + "/sink")
			require.NoError(t, err)
			sub.DeadLetter = &duckv1.Addressable{URL: sinkURL}
			cfg := ChannelConfig{
				StreamName:             "ORDERS",
				Subscriptions:          []Subscription{sub},
				ConsumerConfigTemplate: &v1alpha1.ConsumerConfigTemplate{ConsumerType: v1alpha1.PushConsumerType},
			}
			d := newDeliveryTestDispatcher(js, "worker")
			ctx := logging.WithLogger(t.Context(), zap.NewNop().Sugar())
			require.NoError(t, d.ReconcileConsumers(ctx, cfg, true))
			defer d.consumers[sub.UID].Close() //nolint:errcheck

			// The immutable delivery policy makes JetStream reject the update,
			// leaving the original durable with unlimited deliveries.
			cfg.Subscriptions[0].DeadLetter = nil
			cfg.ConsumerConfigTemplate.DeliverPolicy = v1alpha1.NewDeliverPolicy
			require.Error(t, d.ReconcileConsumers(ctx, cfg, true))
			info, err := js.ConsumerInfo("ORDERS", "worker")
			require.NoError(t, err)
			require.Equal(t, -1, info.Config.MaxDeliver)

			_, err = js.Publish("orders", []byte(`{"specversion":"1.0","type":"order","source":"/orders","id":"1"}`))
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				info, err := js.ConsumerInfo("ORDERS", "worker")
				return err == nil && info.AckFloor.Stream == 1 && info.NumAckPending == 0
			}, 3*time.Second, 10*time.Millisecond)
			require.Equal(t, tc.wantCalls, calls.Load())
		})
	}
}

// TestChannelDeadLetterRetries uses the same failure scenarios as the Broker
// tests, through both real consumer implementations rather than send alone.
func TestChannelDeadLetterRetries(t *testing.T) {
	for _, consumerType := range []v1alpha1.ConsumerType{v1alpha1.PullConsumerType, v1alpha1.PushConsumerType} {
		t.Run(string(consumerType), func(t *testing.T) {
			for _, tc := range []struct {
				name                string
				subscriberStatus    int
				deadLetterStatuses  []int
				retries             int
				unsetRetry          bool
				replyOnly           bool
				shortenTimeout      bool
				duringBackoff       bool
				fallbackAckWait     time.Duration
				cancelDLS           bool
				timeoutFirst        bool
				invalidSink         bool
				wantSubscriberCalls int64
				wantDeadLetterCalls int64
			}{
				{name: "non-retriable subscriber, DLS recovers", subscriberStatus: 400, deadLetterStatuses: []int{503, 202}, retries: 2, wantSubscriberCalls: 1, wantDeadLetterCalls: 2},
				{name: "subscriber exhausted, DLS recovers", subscriberStatus: 503, deadLetterStatuses: []int{503, 503, 202}, retries: 2, wantSubscriberCalls: 3, wantDeadLetterCalls: 3},
				{name: "DLS retries exhausted", subscriberStatus: 400, deadLetterStatuses: []int{503}, retries: 2, wantSubscriberCalls: 1, wantDeadLetterCalls: 3},
				{name: "non-retriable DLS response", subscriberStatus: 400, deadLetterStatuses: []int{400}, retries: 2, wantSubscriberCalls: 1, wantDeadLetterCalls: 1},
				{name: "DLS request timeout recovers", subscriberStatus: 400, deadLetterStatuses: []int{503, 202}, retries: 2, timeoutFirst: true, wantSubscriberCalls: 1, wantDeadLetterCalls: 2},
				{name: "reply-only destination accepts event", replyOnly: true, subscriberStatus: 202, wantSubscriberCalls: 1},
				{name: "reply-only destination fails", replyOnly: true, subscriberStatus: 400, deadLetterStatuses: []int{503, 202}, retries: 1, wantSubscriberCalls: 1, wantDeadLetterCalls: 2},
				{name: "timeout shortened during sink backoff", shortenTimeout: true, duringBackoff: true, subscriberStatus: 400, deadLetterStatuses: []int{503, 202}, retries: 1, wantSubscriberCalls: 1, wantDeadLetterCalls: 2},
				{name: "timeout removed during sink backoff", shortenTimeout: true, duringBackoff: true, fallbackAckWait: 150 * time.Millisecond, subscriberStatus: 400, deadLetterStatuses: []int{503, 202}, retries: 1, wantSubscriberCalls: 1, wantDeadLetterCalls: 2},
				{name: "sink backoff exceeds updated AckWait", shortenTimeout: true, subscriberStatus: 400, deadLetterStatuses: []int{503, 202}, retries: 1, wantSubscriberCalls: 1, wantDeadLetterCalls: 2},
				{name: "missing subscriber URL", subscriberStatus: -1, deadLetterStatuses: []int{202}, wantDeadLetterCalls: 1},
				{name: "sink setup failure after non-retriable response", subscriberStatus: 400, invalidSink: true, retries: 2, wantSubscriberCalls: 1},
				{name: "zero retries", subscriberStatus: 400, deadLetterStatuses: []int{503}, retries: 0, wantSubscriberCalls: 1, wantDeadLetterCalls: 1},
				{name: "unset retries", subscriberStatus: 400, deadLetterStatuses: []int{503}, unsetRetry: true, wantSubscriberCalls: 1, wantDeadLetterCalls: 1},
				{name: "consumer canceled during DLS", subscriberStatus: 400, deadLetterStatuses: []int{503}, retries: 2, cancelDLS: true, wantSubscriberCalls: 1, wantDeadLetterCalls: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					s := dispatchertesting.RunBasicJetstreamServer()
					defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s)
					conn, js := dispatchertesting.JsClient(t, s)
					defer conn.Close()
					const stream, subject, consumerName = "PARITY", "events", "consumer"
					if _, err := js.AddStream(&nats.StreamConfig{Name: stream, Subjects: []string{subject}, Storage: nats.MemoryStorage}); err != nil {
						t.Fatal(err)
					}
					var subscriberCalls, deadLetterCalls atomic.Int64
					subscriber := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						subscriberCalls.Add(1)
						w.WriteHeader(tc.subscriberStatus)
						_, _ = w.Write([]byte("subscriber failure"))
					}))
					defer subscriber.Close()
					started := make(chan struct{}, 1)
					interrupted := make(chan struct{}, 1)
					dls := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						call := int(deadLetterCalls.Add(1))
						if len(tc.deadLetterStatuses) == 0 {
							t.Error("unexpected dead letter delivery")
							w.WriteHeader(http.StatusAccepted)
							return
						}
						if subscriberCalls.Load() != tc.wantSubscriberCalls {
							t.Errorf("subscriber called again during DLS: %d", subscriberCalls.Load())
						}
						info, err := js.ConsumerInfo(stream, consumerName)
						if err != nil || info.NumAckPending != 1 {
							t.Errorf("pending during DLS: %+v, %v", info, err)
						}
						if got := r.Header.Get("Ce-Knativeerrorcode"); got != strconv.Itoa(tc.subscriberStatus) {
							t.Errorf("original error code changed: %q", got)
						}
						if got := strings.TrimSuffix(r.Header.Get("Ce-Knativeerrordest"), "/"); got != subscriber.URL && tc.subscriberStatus != -1 {
							t.Errorf("original error destination changed: %q", got)
						}
						if got := r.Header.Get("Ce-Knativeerrordata"); got != base64.StdEncoding.EncodeToString([]byte("subscriber failure")) && tc.subscriberStatus != -1 {
							t.Errorf("original error body changed: %q", got)
						}
						data, err := io.ReadAll(r.Body)
						var original struct {
							Value int `json:"value"`
						}
						if err != nil || json.Unmarshal(data, &original) != nil || original.Value != 7 || r.Header.Get("Ce-Id") != "parity-event" {
							t.Errorf("original event changed: %q, %v", data, err)
						}
						if tc.timeoutFirst && call == 1 {
							<-r.Context().Done()
							return
						}
						if tc.cancelDLS {
							started <- struct{}{}
							<-r.Context().Done()
							interrupted <- struct{}{}
							return
						}
						w.WriteHeader(tc.deadLetterStatuses[min(call, len(tc.deadLetterStatuses))-1])
					}))
					defer dls.Close()
					var retryConfig *kncloudevents.RetryConfig
					if !tc.unsetRetry {
						cfg := kncloudevents.NoRetries()
						cfg.RetryMax = tc.retries
						cfg.CheckRetry = kncloudevents.SelectiveRetry
						cfg.RequestTimeout = 500 * time.Millisecond
						if tc.fallbackAckWait > 0 {
							cfg.RequestTimeout = 0
						}
						if tc.timeoutFirst {
							cfg.RequestTimeout = 300 * time.Millisecond
						}
						cfg.Backoff = func(attempt int, _ *http.Response) time.Duration {
							if tc.shortenTimeout {
								if tc.duringBackoff {
									select {
									case started <- struct{}{}:
									default:
									}
								}
								return 1500 * time.Millisecond
							}
							if tc.cancelDLS {
								// Shutdown must also interrupt a pending retry delay.
								return 5 * time.Second
							}
							return time.Duration(attempt+1) * 50 * time.Millisecond
						}
						retryConfig = &cfg
					}
					subscriberURL, _ := apis.ParseURL(subscriber.URL)
					if tc.subscriberStatus == -1 {
						subscriberURL = nil
					}
					dlsURL, _ := apis.ParseURL(dls.URL)
					if tc.invalidSink {
						dlsURL.Host = "example.test:invalid-port"
					}
					subscription := Subscription{UID: "consumer", Subscription: fanout.Subscription{Subscriber: duckv1.Addressable{URL: subscriberURL}, DeadLetter: &duckv1.Addressable{URL: dlsURL}, RetryConfig: retryConfig}}
					if tc.replyOnly {
						subscription.Reply = &duckv1.Addressable{URL: subscriberURL}
						subscription.Subscriber = duckv1.Addressable{}
					}
					if tc.shortenTimeout {
						initial := *retryConfig
						initial.RequestTimeout = 15 * time.Second
						subscription.RetryConfig = &initial
					}
					template := &v1alpha1.ConsumerConfigTemplate{ConsumerType: consumerType, FetchMaxWait: metav1.Duration{Duration: 20 * time.Millisecond}}
					template.AckWait.Duration = tc.fallbackAckWait
					if consumerType == v1alpha1.PullConsumerType {
						template.FilterSubject = subject
					}
					channelConfig := ChannelConfig{StreamName: stream, ConsumerConfigTemplate: template, Subscriptions: []Subscription{subscription}}
					ctx := logging.WithLogger(t.Context(), zap.NewNop().Sugar())
					d := newDeliveryTestDispatcher(js, consumerName)
					require.NoError(t, d.ReconcileConsumers(ctx, channelConfig, true))
					stop := sync.OnceValue(d.consumers[subscription.UID].Close)
					defer func() {
						if err := stop(); err != nil {
							t.Errorf("Close: %v", err)
						}
					}()
					if tc.shortenTimeout && !tc.duringBackoff {
						channelConfig.Subscriptions[0].RetryConfig = retryConfig
						require.NoError(t, d.ReconcileConsumers(ctx, channelConfig, true))
					}
					event := &nats.Msg{Subject: subject, Header: nats.Header{"Content-Type": []string{"application/cloudevents+json"}}, Data: []byte(`{"specversion":"1.0","type":"test.type","source":"test/source","id":"parity-event","data":{"value":7}}`)}
					if _, err := js.PublishMsg(event); err != nil {
						t.Fatal(err)
					}
					if tc.duringBackoff {
						select {
						case <-started:
						case <-time.After(3 * time.Second):
							t.Fatal("sink backoff did not start")
						}
						channelConfig.Subscriptions[0].RetryConfig = retryConfig
						require.NoError(t, d.ReconcileConsumers(ctx, channelConfig, true))
					}
					if tc.cancelDLS {
						select {
						case <-started:
						case <-time.After(5 * time.Second):
							t.Fatal("DLS never started")
						}
						if err := stop(); err != nil {
							t.Fatal(err)
						}
						select {
						case <-interrupted:
						case <-time.After(2 * time.Second):
							t.Fatal("sink request survived cancellation")
						}
						info, err := js.ConsumerInfo(stream, consumerName)
						if err != nil || info.NumAckPending != 1 {
							t.Fatalf("canceled DLS was settled: %+v, %v", info, err)
						}
					} else {
						require.Eventually(t, func() bool {
							info, err := js.ConsumerInfo(stream, consumerName)
							return err == nil && info.NumAckPending == 0 && info.NumPending == 0
						}, 5*time.Second, 10*time.Millisecond, "message not settled")
					}
					if tc.fallbackAckWait > 0 {
						require.NoError(t, d.ReconcileConsumers(ctx, channelConfig, true))
						info, err := js.ConsumerInfo(stream, consumerName)
						require.NoError(t, err)
						require.Equal(t, tc.fallbackAckWait, info.Config.AckWait)
					}
					if got := subscriberCalls.Load(); got != tc.wantSubscriberCalls {
						t.Errorf("subscriber calls=%d, want %d", got, tc.wantSubscriberCalls)
					}
					if got := deadLetterCalls.Load(); got != tc.wantDeadLetterCalls {
						t.Errorf("DLS calls=%d, want %d", got, tc.wantDeadLetterCalls)
					}
				})
			}
		})
	}
}

type deliveryDuringUpdate struct {
	nats.JetStreamContext
	deliver func()
}

func (js deliveryDuringUpdate) UpdateConsumer(stream string, cfg *nats.ConsumerConfig, opts ...nats.JSOpt) (*nats.ConsumerInfo, error) {
	js.deliver()
	return js.JetStreamContext.UpdateConsumer(stream, cfg, opts...)
}

func TestShorterAckWaitUnderContinuousDelivery(t *testing.T) {
	s := dispatchertesting.RunBasicJetstreamServer()
	defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s)
	conn, js := dispatchertesting.JsClient(t, s)
	defer conn.Close()
	const stream, subject, consumer = "ORDERS", "orders", "worker"
	_, err := js.AddStream(&nats.StreamConfig{Name: stream, Subjects: []string{subject}, Storage: nats.MemoryStorage})
	require.NoError(t, err)

	// Another replica owns the first delivery. The leader must protect it
	// even though there is no local handler for that message.
	d := newDeliveryTestDispatcher(js, consumer)
	var requeues []types.NamespacedName
	d.enqueueAfter = func(key types.NamespacedName, delay time.Duration) {
		require.Positive(t, delay)
		requeues = append(requeues, key)
	}
	cfg := ChannelConfig{
		ChannelReference:       channel.ChannelReference{Name: "orders", Namespace: "default"},
		StreamName:             stream,
		ConsumerConfigTemplate: &v1alpha1.ConsumerConfigTemplate{ConsumerType: v1alpha1.PullConsumerType},
	}
	sub := Subscription{UID: consumer}
	sub.DeadLetter = &duckv1.Addressable{URL: apis.HTTP("sink.example")}
	initial, err := d.ensureConsumer(cfg, sub, true)
	require.NoError(t, err)
	renewalWindow := d.renewalWindow(initial, time.Now())
	require.Equal(t, initial.Config.AckWait, renewalWindow(t.Context()))
	remote, err := js.PullSubscribe(subject, consumer, nats.Bind(stream, consumer))
	require.NoError(t, err)
	fetch := func() *nats.Msg {
		t.Helper()
		_, err := js.Publish(subject, []byte("event"))
		require.NoError(t, err)
		msgs, err := remote.Fetch(1, nats.MaxWait(time.Second))
		require.NoError(t, err)
		return msgs[0]
	}

	// ConsumerInfo sees no pending messages. One arrives before the update.
	var first *nats.Msg
	d.js = deliveryDuringUpdate{js, func() { first = fetch() }}
	cfg.ConsumerConfigTemplate.AckWait.Duration = 150 * time.Millisecond
	pending, err := d.ensureConsumer(cfg, sub, true)
	require.NoError(t, err)
	require.Equal(t, initial.Config.AckWait, pending.Config.AckWait)
	require.Equal(t, []types.NamespacedName{{Namespace: cfg.Namespace, Name: cfg.Name}}, requeues)

	// The first delivery can still use a cached window. After caches expire,
	// the leader records the last delivery that might need protection.
	d.js = js
	time.Sleep(ackWaitRefreshInterval)
	pending, err = d.ensureConsumer(cfg, sub, true)
	require.NoError(t, err)
	require.Equal(t, initial.Config.AckWait, pending.Config.AckWait)
	require.Len(t, requeues, 2)

	// This replica never received the template update. A new request must
	// learn the shorter window while the first delivery is still pending.
	second := fetch()
	require.Equal(t, cfg.ConsumerConfigTemplate.AckWait.Duration, renewalWindow(t.Context()))
	ctx := jsutils.WithDeliveryContext(t.Context(), initial.Config.AckWait, renewalWindow)
	_, stop, err := jsutils.StartDelivery(ctx, second)
	require.NoError(t, err)
	defer stop()
	require.NoError(t, first.AckSync())
	updated, err := d.ensureConsumer(cfg, sub, true)
	require.NoError(t, err)
	require.Equal(t, 1, updated.NumAckPending)
	require.Equal(t, cfg.ConsumerConfigTemplate.AckWait.Duration, updated.Config.AckWait)
	require.Len(t, requeues, 2)
	require.NotContains(t, updated.Config.Metadata, pendingAckWaitKey)
	_, err = remote.Fetch(1, nats.MaxWait(3*updated.Config.AckWait))
	require.ErrorIs(t, err, nats.ErrTimeout)
	require.NoError(t, second.AckSync())
}

// Interrupt the first sink request after the final subscriber attempt. Verify
// recovery with an actual fetch, not just a transient NumAckPending value.
func TestInterruptedFinalDeliveryResumesAtDeadLetterSink(t *testing.T) {
	s := dispatchertesting.RunBasicJetstreamServer()
	defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s)
	conn, js := dispatchertesting.JsClient(t, s)
	defer conn.Close()
	const stream, subject, consumer = "RECOVERY", "recover", "worker"
	_, err := js.AddStream(&nats.StreamConfig{Name: stream, Subjects: []string{subject}, Storage: nats.MemoryStorage})
	require.NoError(t, err)

	var calls atomic.Int32
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer dest.Close()
	var attempts atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Ce-Id") != "recover-me" {
			t.Error("missing original event")
		}
		if attempts.Add(1) == 1 {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return
		}
		if code := r.Header.Get("Ce-Knativeerrorcode"); code != "-1" {
			t.Errorf("recovered event error code = %q", code)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer sink.Close()
	destURL, _ := apis.ParseURL(dest.URL)
	sinkURL, _ := apis.ParseURL(sink.URL)
	cfg := kncloudevents.NoRetries()
	cfg.RequestTimeout = time.Second
	sub := Subscription{UID: consumer, Subscription: fanout.Subscription{Subscriber: duckv1.Addressable{URL: destURL}, DeadLetter: &duckv1.Addressable{URL: sinkURL}, RetryConfig: &cfg}}
	channel := ChannelConfig{StreamName: stream, ConsumerConfigTemplate: &v1alpha1.ConsumerConfigTemplate{ConsumerType: v1alpha1.PullConsumerType}}
	ctx := logging.WithLogger(context.Background(), zap.NewNop().Sugar())
	d := newDeliveryTestDispatcher(js, consumer)
	// Bind an existing durable that predates dead letter recovery.
	initial := &nats.ConsumerConfig{
		Name: consumer, Durable: consumer, AckPolicy: nats.AckExplicitPolicy,
		MaxDeliver: 1, AckWait: 1500 * time.Millisecond,
	}
	_, err = js.AddConsumer(stream, initial)
	require.NoError(t, err)
	info, err := d.ensureConsumer(channel, sub, true)
	require.NoError(t, err)
	pull, err := js.PullSubscribe(subject, consumer, nats.Bind(stream, consumer))
	require.NoError(t, err)
	_, err = js.Publish(subject, []byte(`{"specversion":"1.0","source":"test","type":"test","id":"recover-me"}`))
	require.NoError(t, err)
	send := func(ctx context.Context) error {
		msgs, err := pull.Fetch(1, nats.MaxWait(4*time.Second))
		require.NoError(t, err)
		_, err = SendMessage(d.dispatcher, ctx, cejs.NewMessage(msgs[0]), sub.Subscriber, info.Config.AckWait, msgs[0], WithDeadLetterSink(sub.DeadLetter), WithRetryConfig(&cfg))
		return err
	}
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, send(short), context.DeadlineExceeded)
	require.NoError(t, send(ctx))
	require.EqualValues(t, 1, calls.Load())
	require.EqualValues(t, 2, attempts.Load())
	info, err = pull.ConsumerInfo()
	require.NoError(t, err)
	require.Zero(t, info.NumAckPending)
	require.EqualValues(t, 1, info.AckFloor.Stream)
}

func TestClosingSinkRetriesDoesNotSkipQueuedSubscriber(t *testing.T) {
	s := dispatchertesting.RunBasicJetstreamServer()
	defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s)
	conn, js := dispatchertesting.JsClient(t, s)
	defer conn.Close()
	_, err := js.AddStream(&nats.StreamConfig{Name: "QUEUED", Subjects: []string{"queued"}, Storage: nats.MemoryStorage})
	require.NoError(t, err)
	pull, err := js.PullSubscribe("queued", "worker", nats.AckExplicit(), nats.AckWait(time.Second))
	require.NoError(t, err)
	_, err = js.Publish("queued", []byte(`{"specversion":"1.0","source":"test","type":"test","id":"queued"}`))
	require.NoError(t, err)
	msgs, err := pull.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	var calls atomic.Int32
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dest.Close()
	addr, err := apis.ParseURL(dest.URL)
	require.NoError(t, err)
	ctx, closeSink := jsutils.WithDeadLetterCancel(logging.WithLogger(context.Background(), zap.NewNop().Sugar()))
	closeSink(ErrConsumerClosed)
	md := kncloudevents.NewDispatcher(eventingtls.ClientConfig{}, nil)
	_, err = SendMessage(md, ctx, cejs.NewMessage(msgs[0]), duckv1.Addressable{URL: addr}, time.Second, msgs[0], WithDeadLetterSink(&duckv1.Addressable{URL: addr}))
	require.NoError(t, err)
	require.EqualValues(t, 1, calls.Load())
	info, err := pull.ConsumerInfo()
	require.NoError(t, err)
	require.EqualValues(t, 1, info.AckFloor.Stream)
}
