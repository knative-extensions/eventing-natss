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
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"

	brokerutils "knative.dev/eventing-natss/pkg/broker/utils"
	natsTesting "knative.dev/eventing-natss/pkg/channel/jetstream/dispatcher/testing"
	"knative.dev/eventing/pkg/kncloudevents"
)

// subscribeTimeoutTest uses the production consumer manager and dispatcher.
// Only the server's AckWait is shortened in tests that exercise its extension.
func subscribeTimeoutTest(t *testing.T, subscriberURL, ingressURL, dlsURL string, retry *kncloudevents.RetryConfig, timeout, ackWait time.Duration) (*ConsumerManager, nats.JetStreamContext, string, string) {
	t.Helper()
	s := natsTesting.RunBasicJetstreamServer()
	t.Cleanup(func() { natsTesting.ShutdownJSServerAndRemoveStorage(t, s) })
	conn, js := natsTesting.JsClient(t, s)
	t.Cleanup(conn.Close)
	stream, consumer := setupStreamAndConsumer(t, js, "default", "timeout-broker", "timeout-trigger")
	info, err := js.ConsumerInfo(stream, consumer)
	require.NoError(t, err)
	info.Config.AckWait = ackWait
	info.Config.MaxDeliver = retry.RetryMax + 1
	if dlsURL != "" {
		info.Config.MaxDeliver = -1
	}
	_, err = js.UpdateConsumer(stream, &info.Config)
	require.NoError(t, err)

	cm := newConsumerManagerForTest(t, conn, js, &ConsumerManagerConfig{
		FetchBatchSize: 1,
		FetchTimeout:   100 * time.Millisecond,
		MaxConcurrency: 2,
	})
	t.Cleanup(func() { require.NoError(t, cm.Close()) })
	address := func(raw string) *duckv1.Addressable {
		if raw == "" {
			return nil
		}
		u, err := apis.ParseURL(raw)
		require.NoError(t, err)
		return &duckv1.Addressable{URL: u}
	}
	require.NoError(t, cm.SubscribeTrigger(
		makeTriggerWithUID("default", "timeout-trigger", "timeout-broker", "timeout-trigger"),
		makeTestBrokerForNats("default", "timeout-broker"),
		*address(subscriberURL), address(ingressURL), address(dlsURL), retry,
		&kncloudevents.RetryConfig{
			RequestTimeout: timeout,
			CheckRetry:     func(context.Context, *http.Response, error) (bool, error) { return false, nil },
		},
	))
	return cm, js, stream, consumer
}

func waitTimeoutMessageSettled(t *testing.T, js nats.JetStreamContext, stream, consumer string) {
	t.Helper()
	require.Eventually(t, func() bool {
		info, err := js.ConsumerInfo(stream, consumer)
		return err == nil && info.NumAckPending == 0 && info.AckFloor.Stream == 1
	}, 5*time.Second, 10*time.Millisecond, "message was not acknowledged")
}

func TestDeliveryTimeout_RetryAndDeadLetter(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dls     bool
		backoff time.Duration
	}{
		{name: "dead letter sink", dls: true},
		{name: "backoff before retry", dls: true, backoff: 150 * time.Millisecond},
		{name: "no dead letter sink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := make(chan time.Time, 10)
			subscriber := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				attempts <- time.Now()
				<-r.Context().Done()
			}))
			t.Cleanup(subscriber.Close)
			deliveries := make(chan string, 10)
			dls := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				deliveries <- r.Header.Get("Ce-Id")
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(dls.Close)
			dlsURL := ""
			if tc.dls {
				dlsURL = dls.URL
			}
			const timeout = 200 * time.Millisecond
			ackWait := brokerutils.ConsumerAckWait(timeout)
			_, js, stream, consumer := subscribeTimeoutTest(t, subscriber.URL, "", dlsURL,
				&kncloudevents.RetryConfig{RetryMax: 2, Backoff: func(int, *http.Response) time.Duration { return tc.backoff }}, timeout, ackWait)
			start := time.Now()
			publishStructuredCE(t, js, brokerutils.BrokerPublishSubjectName("default", "timeout-broker"), "timeout-event")
			waitTimeoutMessageSettled(t, js, stream, consumer)
			require.Less(t, time.Since(start), 5*time.Second, "retries must use NAK, not AckWait expiry")
			require.Len(t, attempts, 3)
			previous := <-attempts
			for range 2 {
				current := <-attempts
				// The client starts its timeout just before the server records the
				// request. Allow that small difference while checking that the
				// backoff follows the failed request, rather than overlapping it.
				require.GreaterOrEqual(t, current.Sub(previous), timeout+tc.backoff-20*time.Millisecond)
				previous = current
			}
			if tc.dls {
				require.Len(t, deliveries, 1)
				require.Equal(t, "timeout-event", <-deliveries)
			} else {
				require.Empty(t, deliveries)
			}
		})
	}
}

func TestDeliveryTimeout_ExtendsAckWaitForReply(t *testing.T) {
	attempts := make(chan struct{}, 10)
	subscriber := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts <- struct{}{}
		time.Sleep(time.Second)
		w.Header().Set("Content-Type", "application/cloudevents+json")
		_, _ = io.WriteString(w, `{"specversion":"1.0","id":"reply-event","source":"test/reply","type":"test.reply"}`)
	}))
	t.Cleanup(subscriber.Close)
	replies := make(chan string, 10)
	ingress := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(800 * time.Millisecond)
		replies <- r.Header.Get("Ce-Id")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(ingress.Close)
	_, js, stream, consumer := subscribeTimeoutTest(t, subscriber.URL, ingress.URL, "",
		&kncloudevents.RetryConfig{RetryMax: 2}, 2*time.Second, 1500*time.Millisecond)
	publishStructuredCE(t, js, brokerutils.BrokerPublishSubjectName("default", "timeout-broker"), "reply-original")
	waitTimeoutMessageSettled(t, js, stream, consumer)
	require.Equal(t, "reply-event", receiveWithin(t, replies, "reply did not reach ingress"))
	require.Len(t, attempts, 1)
	<-attempts
	select {
	case <-attempts:
		t.Fatal("subscriber was called again while forwarding the reply")
	case <-time.After(2 * time.Second):
	}
	require.Empty(t, replies, "reply was forwarded more than once")
}

func TestDeliveryTimeout_UnsubscribeFinishesDeadLetter(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		retries     int
		wantPending bool
	}{
		{"accepted", http.StatusNoContent, 2, false},
		{"failed with retries left", http.StatusServiceUnavailable, 2, true},
		{"failed on final attempt", http.StatusServiceUnavailable, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subscriber := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
			}))
			t.Cleanup(subscriber.Close)
			started := make(chan string, 4)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			dls := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				started <- r.Header.Get("Ce-Id")
				<-release
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(dls.Close)
			cm, js, stream, consumer := subscribeTimeoutTest(t, subscriber.URL, "", dls.URL,
				&kncloudevents.RetryConfig{RetryMax: tc.retries}, 2*time.Second, brokerutils.ConsumerAckWait(2*time.Second))
			t.Cleanup(unblock)
			stopping := cm.subscriptions["timeout-trigger"].dispatchCtx.Done()
			publishStructuredCE(t, js, brokerutils.BrokerPublishSubjectName("default", "timeout-broker"), "shutdown-dls")
			require.Equal(t, "shutdown-dls", receiveWithin(t, started, "dead letter request did not start"))
			done := make(chan error, 1)
			go func() { done <- cm.UnsubscribeTrigger("timeout-trigger") }()
			receiveWithin(t, stopping, "unsubscribe did not start")
			unblock()
			require.NoError(t, receiveWithin(t, done, "unsubscribe did not finish"))
			require.Empty(t, started, "sink was retried after shutdown")
			if !tc.wantPending {
				waitTimeoutMessageSettled(t, js, stream, consumer)
			} else {
				info, err := js.ConsumerInfo(stream, consumer)
				require.NoError(t, err)
				require.Equal(t, 1, info.NumAckPending)
			}
		})
	}
}

func TestUnsubscribeInterruptsDeadLetterBackoff(t *testing.T) {
	subscriber := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer subscriber.Close()
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer sink.Close()
	waiting := make(chan struct{}, 1)
	retry := &kncloudevents.RetryConfig{RetryMax: 1, Backoff: func(int, *http.Response) time.Duration {
		waiting <- struct{}{}
		return time.Minute
	}}
	cm, js, stream, consumer := subscribeTimeoutTest(t, subscriber.URL, "", sink.URL,
		retry, time.Second, brokerutils.ConsumerAckWait(time.Second))
	publishStructuredCE(t, js, brokerutils.BrokerPublishSubjectName("default", "timeout-broker"), "backoff")
	receiveWithin(t, waiting, "sink did not enter backoff")
	done := make(chan error, 1)
	go func() { done <- cm.UnsubscribeTrigger("timeout-trigger") }()
	require.NoError(t, receiveWithin(t, done, "unsubscribe waited for sink backoff"))
	info, err := js.ConsumerInfo(stream, consumer)
	require.NoError(t, err)
	require.Equal(t, 1, info.NumAckPending)
}

func TestDeliveryTimeout_CanceledSubscriberStaysPending(t *testing.T) {
	started := make(chan struct{}, 10)
	subscriber := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(subscriber.Close)
	deliveries := make(chan struct{}, 10)
	dls := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deliveries <- struct{}{}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(dls.Close)
	cm, js, stream, consumer := subscribeTimeoutTest(t, subscriber.URL, "", dls.URL,
		&kncloudevents.RetryConfig{}, 5*time.Second, time.Second)
	publishStructuredCE(t, js, brokerutils.BrokerPublishSubjectName("default", "timeout-broker"), "canceled-event")
	receiveWithin(t, started, "subscriber request did not start")
	require.NoError(t, cm.UnsubscribeTrigger("timeout-trigger"))
	info, err := js.ConsumerInfo(stream, consumer)
	require.NoError(t, err)
	require.EqualValues(t, 1, info.NumAckPending)
	require.Zero(t, info.AckFloor.Stream)
	require.Empty(t, deliveries, "canceled request must not go to the dead letter sink")

	// JetStream counts the interrupted request as a delivery even though
	// the subscriber never responded. A replacement must still try it.
	recovered := make(chan string, 2)
	replacement := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recovered <- r.Header.Get("Ce-Id")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer replacement.Close()
	target, err := apis.ParseURL(replacement.URL)
	require.NoError(t, err)
	sink, err := apis.ParseURL(dls.URL)
	require.NoError(t, err)
	require.NoError(t, cm.SubscribeTrigger(
		makeTriggerWithUID("default", "timeout-trigger", "timeout-broker", "timeout-trigger"),
		makeTestBrokerForNats("default", "timeout-broker"), duckv1.Addressable{URL: target},
		nil, &duckv1.Addressable{URL: sink}, &kncloudevents.RetryConfig{}, nil))
	waitTimeoutMessageSettled(t, js, stream, consumer)
	require.Equal(t, "canceled-event", receiveWithin(t, recovered, "interrupted request was skipped"))
	require.Empty(t, deliveries)
}

// A long dead letter backoff must not trigger subscriber redelivery. Once
// shutdown interrupts delivery, JetStream must be able to redeliver again.
func TestDeadLetterKeepsMessagePendingUntilShutdown(t *testing.T) {
	s := natsTesting.RunBasicJetstreamServer()
	defer natsTesting.ShutdownJSServerAndRemoveStorage(t, s)
	conn, js := natsTesting.JsClient(t, s)
	defer conn.Close()

	const ackWait = 400 * time.Millisecond
	stream, consumer := setupStreamAndConsumer(t, js, "default", "dls-broker", "dls-trigger")
	info, err := js.ConsumerInfo(stream, consumer)
	require.NoError(t, err)
	info.Config.AckWait = ackWait
	info.Config.MaxDeliver = -1
	_, err = js.UpdateConsumer(stream, &info.Config)
	require.NoError(t, err)

	subject := brokerutils.BrokerPublishSubjectName("default", "dls-broker")
	sub, err := js.PullSubscribe(subject+".>", consumer, nats.Bind(stream, consumer))
	require.NoError(t, err)
	publishStructuredCE(t, js, subject, "dls-event")
	msgs, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)

	ctx, shutdown := context.WithCancel(logCtx())
	defer shutdown()
	delivery, stop := deadLetterContext(ctx, msgs[0], ackWait)
	defer stop()
	_, err = sub.Fetch(1, nats.MaxWait(2*ackWait))
	require.ErrorIs(t, err, nats.ErrTimeout)
	require.NoError(t, delivery.Err())

	shutdown()
	receiveWithin(t, delivery.Done(), "dead letter delivery did not stop after shutdown")
	redelivered, err := sub.Fetch(1, nats.MaxWait(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, msgs[0].Data, redelivered[0].Data)
	require.NoError(t, redelivered[0].AckSync())
}
