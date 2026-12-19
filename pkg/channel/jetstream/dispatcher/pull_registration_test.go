/*
Copyright 2026 The Knative Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package dispatcher

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"knative.dev/eventing-natss/pkg/apis/messaging/v1alpha1"
	dispatchertesting "knative.dev/eventing-natss/pkg/channel/jetstream/dispatcher/testing"
	"knative.dev/eventing-natss/pkg/channel/jetstream/utils"
	"knative.dev/eventing/pkg/channel"
	"knative.dev/eventing/pkg/eventingtls"
	"knative.dev/eventing/pkg/kncloudevents"
	"knative.dev/pkg/apis"
	"knative.dev/pkg/logging"
	logtesting "knative.dev/pkg/logging/testing"
)

type failedPullBinding struct {
	nats.JetStreamContext
}

func (*failedPullBinding) PullSubscribe(string, string, ...nats.SubOpt) (*nats.Subscription, error) {
	return nil, nats.ErrTimeout
}

func TestReconcilePullConsumersDoesNotWaitForClose(t *testing.T) {
	s := dispatchertesting.RunBasicJetstreamServer()
	defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s)
	conn, js := dispatchertesting.JsClient(t, s)
	defer conn.Close()
	ctx := logging.WithLogger(context.Background(), logtesting.TestLogger(t))
	_, err := js.AddStream(&nats.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>"}, Storage: nats.MemoryStorage})
	require.NoError(t, err)
	d := newTestDispatcher(js)
	d.dispatcher = kncloudevents.NewDispatcher(eventingtls.ClientConfig{}, nil)
	config := ChannelConfig{StreamName: "ORDERS", ChannelReference: channel.ChannelReference{Name: "orders", Namespace: "default"},
		ConsumerConfigTemplate: &v1alpha1.ConsumerConfigTemplate{ConsumerType: v1alpha1.PullConsumerType, FilterSubject: "orders.new"},
		Subscriptions:          []Subscription{{UID: "worker-a"}, {UID: "worker-b"}}}
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dest.Close()
	for i := range config.Subscriptions {
		config.Subscriptions[i].Subscriber.URL, err = apis.ParseURL(dest.URL)
		require.NoError(t, err)
	}
	reconcile := func() {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- d.ReconcileConsumers(ctx, config, true) }()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Fatal("reconcile blocked on the pull loop")
		}
	}
	reconcile()
	require.Len(t, d.consumers, 2)
	c := d.consumers["worker-a"].(*PullConsumer)
	require.NoError(t, js.DeleteConsumer("ORDERS", utils.ConsumerName("worker-a")))
	reconcile()
	info, err := js.ConsumerInfo("ORDERS", utils.ConsumerName("worker-a"))
	require.NoError(t, err)
	require.Empty(t, info.Config.DeliverSubject)
	// A drained binding must not be mistaken for an active consumer.
	drained := d.consumers["worker-b"].(*PullConsumer).natsConsumer
	require.NoError(t, drained.Drain())
	require.Eventually(t, func() bool { return !drained.IsValid() }, time.Second, time.Millisecond)
	retry := kncloudevents.NoRetries()
	retry.RetryMax = 3
	retry.RequestTimeout = time.Second
	config.Subscriptions[1].RetryConfig = &retry
	d.js = &failedPullBinding{JetStreamContext: js}
	require.Error(t, d.ReconcileConsumers(ctx, config, true))
	require.Same(t, drained, d.consumers["worker-b"].(*PullConsumer).natsConsumer)
	d.js = js
	reconcile()
	info, err = js.ConsumerInfo("ORDERS", utils.ConsumerName("worker-b"))
	require.NoError(t, err)
	require.Equal(t, 4, info.Config.MaxDeliver)
	require.Equal(t, time.Second+500*time.Millisecond, info.Config.AckWait)
	rebound := d.consumers["worker-b"].(*PullConsumer).natsConsumer
	require.NotSame(t, drained, rebound)
	require.True(t, rebound.IsValid())
	_, err = js.Publish("orders.new", []byte(`{"specversion":"1.0","source":"/orders","type":"new","id":"1"}`))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		info, err := js.ConsumerInfo("ORDERS", utils.ConsumerName("worker-b"))
		return err == nil && info.AckFloor.Stream == 1
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, rebound.Drain())
	require.Eventually(t, func() bool { return !rebound.IsValid() }, time.Second, time.Millisecond)
	// JetStream rejects a change to the durable's delivery policy. Removal
	// must still find the durable even though the local binding is gone.
	config.ConsumerConfigTemplate.DeliverPolicy = v1alpha1.NewDeliverPolicy
	require.Error(t, d.ReconcileConsumers(ctx, config, true))
	config.Subscriptions = nil
	reconcile()
	_, err = js.ConsumerInfo("ORDERS", utils.ConsumerName("worker-b"))
	require.ErrorIs(t, err, nats.ErrConsumerNotFound)
	require.Empty(t, d.consumers)
	require.False(t, c.natsConsumer.IsValid())
	require.ErrorIs(t, c.Start(), ErrConsumerClosed)
	require.ErrorIs(t, c.Close(), ErrConsumerClosed)
	_, err = js.ConsumerInfo("ORDERS", utils.ConsumerName("worker-a"))
	require.ErrorIs(t, err, nats.ErrConsumerNotFound)
}

// A slow subscriber must not block the next reconciliation, even while
// the original request is still waiting for a response.
func TestReconcileDuringPullDelivery(t *testing.T) {
	s := dispatchertesting.RunBasicJetstreamServer()
	defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s)
	conn, js := dispatchertesting.JsClient(t, s)
	defer conn.Close()
	ctx := logging.WithLogger(context.Background(), logtesting.TestLogger(t))
	_, err := js.AddStream(&nats.StreamConfig{Name: "ORDERS", Subjects: []string{"orders"}, Storage: nats.MemoryStorage})
	require.NoError(t, err)
	d := newTestDispatcher(js)
	d.dispatcher = kncloudevents.NewDispatcher(eventingtls.ClientConfig{}, nil)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		w.WriteHeader(http.StatusAccepted)
	}))
	defer slow.Close()
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer fast.Close()
	config := ChannelConfig{StreamName: "ORDERS", ChannelReference: channel.ChannelReference{Name: "orders", Namespace: "default"},
		ConsumerConfigTemplate: &v1alpha1.ConsumerConfigTemplate{ConsumerType: v1alpha1.PullConsumerType},
		Subscriptions:          []Subscription{{UID: "worker"}}}
	config.Subscriptions[0].Subscriber.URL, err = apis.ParseURL(slow.URL)
	require.NoError(t, err)
	require.NoError(t, d.ReconcileConsumers(ctx, config, true))
	defer d.consumers["worker"].Close() //nolint:errcheck
	defer unblock()
	_, err = js.Publish("orders", []byte(`{"specversion":"1.0","source":"/orders","type":"new","id":"1"}`))
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("pull delivery did not start")
	}
	config.Subscriptions[0].Subscriber.URL, err = apis.ParseURL(fast.URL)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- d.ReconcileConsumers(ctx, config, true) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("reconcile waited for the subscriber response")
	}
	unblock()
	require.Eventually(t, func() bool {
		info, err := js.ConsumerInfo("ORDERS", utils.ConsumerName("worker"))
		return err == nil && info.AckFloor.Stream == 1
	}, 3*time.Second, 10*time.Millisecond)
}
