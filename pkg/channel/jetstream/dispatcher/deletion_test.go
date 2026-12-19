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
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"knative.dev/eventing-natss/pkg/apis/messaging/v1alpha1"
	dispatchertesting "knative.dev/eventing-natss/pkg/channel/jetstream/dispatcher/testing"
	"knative.dev/eventing-natss/pkg/channel/jetstream/utils"
	"knative.dev/eventing-natss/pkg/client/clientset/versioned/fake"
	reconciletesting "knative.dev/eventing-natss/pkg/reconciler/testing"
	"knative.dev/eventing/pkg/channel"
	"knative.dev/eventing/pkg/kncloudevents"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/logging"
)

type failFirstDelete struct {
	nats.JetStreamContext
	attempts   int
	failUpdate bool
}

func (js *failFirstDelete) UpdateConsumer(stream string, cfg *nats.ConsumerConfig, opts ...nats.JSOpt) (*nats.ConsumerInfo, error) {
	if js.failUpdate {
		return nil, nats.ErrTimeout
	}
	return js.JetStreamContext.UpdateConsumer(stream, cfg, opts...)
}

func (js *failFirstDelete) DeleteConsumer(stream, name string, opts ...nats.JSOpt) error {
	js.attempts++
	if js.attempts == 1 {
		return nats.ErrTimeout
	}
	return js.JetStreamContext.DeleteConsumer(stream, name, opts...)
}

func TestReconcileRetriesDurableDeletionAfterLocalClose(t *testing.T) {
	ctx := logging.WithLogger(t.Context(), zap.NewNop().Sugar())
	setup := func(t *testing.T) (*Dispatcher, *failFirstDelete, ChannelConfig) {
		t.Helper()
		s := dispatchertesting.RunBasicJetstreamServer()
		t.Cleanup(func() { dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s) })
		conn, js := dispatchertesting.JsClient(t, s)
		t.Cleanup(conn.Close)
		_, err := js.AddStream(&nats.StreamConfig{Name: "ORDERS", Subjects: []string{"orders"}, Storage: nats.MemoryStorage})
		require.NoError(t, err)
		fault := &failFirstDelete{JetStreamContext: js}
		d := newTestDispatcher(fault)
		cfg := ChannelConfig{
			StreamName:       "ORDERS",
			ChannelReference: channel.ChannelReference{Name: "orders", Namespace: "default"},
			Subscriptions:    []Subscription{{UID: "worker"}},
		}
		return d, fault, cfg
	}

	t.Run("retry deletes the durable once", func(t *testing.T) {
		d, js, cfg := setup(t)
		require.NoError(t, d.ReconcileConsumers(ctx, cfg, true))
		cfg.Subscriptions = nil
		require.Error(t, d.ReconcileConsumers(ctx, cfg, true))
		require.Empty(t, d.consumers)
		_, err := js.ConsumerInfo(cfg.StreamName, utils.ConsumerName("worker"))
		require.NoError(t, err)
		require.NoError(t, d.ReconcileConsumers(ctx, cfg, true))
		_, err = js.ConsumerInfo(cfg.StreamName, utils.ConsumerName("worker"))
		require.ErrorIs(t, err, nats.ErrConsumerNotFound)
		require.NoError(t, d.ReconcileConsumers(ctx, cfg, true))
		require.Equal(t, 2, js.attempts)
	})

	t.Run("restored subscription updates the existing durable", func(t *testing.T) {
		d, js, cfg := setup(t)
		require.NoError(t, d.ReconcileConsumers(ctx, cfg, true))
		cfg.Subscriptions = nil
		require.Error(t, d.ReconcileConsumers(ctx, cfg, true))
		cfg.Subscriptions = []Subscription{{UID: "worker"}}
		cfg.Subscriptions[0].RetryConfig = &kncloudevents.RetryConfig{RetryMax: 3, RequestTimeout: time.Second}
		require.NoError(t, d.ReconcileConsumers(ctx, cfg, true))
		require.NotNil(t, d.consumers["worker"])
		info, err := js.ConsumerInfo(cfg.StreamName, utils.ConsumerName("worker"))
		require.NoError(t, err)
		require.Equal(t, 4, info.Config.MaxDeliver)
		require.Equal(t, 1500*time.Millisecond, info.Config.AckWait)
		require.Equal(t, 1, js.attempts)
		cfg.Subscriptions = nil
		require.NoError(t, d.ReconcileConsumers(ctx, cfg, true))
	})

	t.Run("failed restoration keeps the durable tracked", func(t *testing.T) {
		d, js, cfg := setup(t)
		require.NoError(t, d.ReconcileConsumers(ctx, cfg, true))
		cfg.Subscriptions = nil
		require.Error(t, d.ReconcileConsumers(ctx, cfg, true))
		cfg.Subscriptions = []Subscription{{UID: "worker"}}
		js.failUpdate = true
		require.Error(t, d.ReconcileConsumers(ctx, cfg, true))
		require.Empty(t, d.consumers)
		cfg.Subscriptions = nil
		require.NoError(t, d.ReconcileConsumers(ctx, cfg, true))
		_, err := js.ConsumerInfo(cfg.StreamName, utils.ConsumerName("worker"))
		require.ErrorIs(t, err, nats.ErrConsumerNotFound)
		require.Equal(t, 2, js.attempts)
	})

	for _, tc := range []struct {
		name                string
		observeBeforeCreate bool
	}{
		{name: "observer sees subscription before consumer creation", observeBeforeCreate: true},
		{name: "observer sees subscription after consumer creation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leader, js, cfg := setup(t)
			observer := newTestDispatcher(js)
			if tc.observeBeforeCreate {
				require.NoError(t, observer.ReconcileConsumers(ctx, cfg, false))
				require.Empty(t, observer.consumers)
			}
			require.NoError(t, leader.ReconcileConsumers(ctx, cfg, true))
			if !tc.observeBeforeCreate {
				require.NoError(t, observer.ReconcileConsumers(ctx, cfg, false))
			}

			cfg.Subscriptions = nil
			require.NoError(t, observer.ReconcileConsumers(ctx, cfg, false))
			require.Zero(t, js.attempts)
			require.Error(t, leader.ReconcileConsumers(ctx, cfg, true))
			require.Equal(t, 1, js.attempts)

			require.NoError(t, observer.ReconcileConsumers(ctx, cfg, true))
			_, err := js.ConsumerInfo(cfg.StreamName, utils.ConsumerName("worker"))
			require.ErrorIs(t, err, nats.ErrConsumerNotFound)
			require.NoError(t, observer.ReconcileConsumers(ctx, cfg, true))
			require.Equal(t, 2, js.attempts)
			require.NoError(t, leader.ReconcileConsumers(ctx, cfg, false))
			require.Empty(t, leader.channelSubscribers)
		})
	}

	t.Run("finalization retries after the stream is gone", func(t *testing.T) {
		d, js, cfg := setup(t)
		require.NoError(t, d.ReconcileConsumers(ctx, cfg, true))
		nc := reconciletesting.NewNatsJetStreamChannel(cfg.Name, cfg.Namespace, reconciletesting.WithNatsJetStreamChannelAddress("orders.example"))
		r := &Reconciler{js: js, dispatcher: d, streamNameFunc: func(*v1alpha1.NatsJetStreamChannel) string { return cfg.StreamName }}
		require.Error(t, r.FinalizeKind(ctx, nc))
		require.NoError(t, r.FinalizeKind(ctx, nc))
		require.Equal(t, 2, js.attempts)
	})
}

func TestDeletionRetryDoesNotBlockOtherSubscriberStatus(t *testing.T) {
	s := dispatchertesting.RunBasicJetstreamServer()
	defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s)
	conn, js := dispatchertesting.JsClient(t, s)
	defer conn.Close()
	ctx := controller.WithEventRecorder(t.Context(), record.NewFakeRecorder(5))
	nc := reconciletesting.NewNatsJetStreamChannel(ncName, testNS,
		reconciletesting.WithNatsJetStreamChannelAddress(channelServiceAddress),
		reconciletesting.WithJetStreamReady,
		reconciletesting.WithNatsJetStreamChannelSubscribers(subscribers[:1]))
	_, err := js.AddStream(&nats.StreamConfig{Name: utils.StreamName(nc), Subjects: []string{"orders"}, Storage: nats.MemoryStorage})
	require.NoError(t, err)
	fault := &failFirstDelete{JetStreamContext: js}
	d := newTestDispatcher(fault)
	r := &Reconciler{js: fault, dispatcher: d, streamNameFunc: utils.StreamName,
		consumerNameFunc: utils.ConsumerName, clientSet: fake.NewSimpleClientset(nc)}
	config := r.newConfigFromChannel(nc)
	config.Subscriptions = []Subscription{{UID: subscriber2UID}}
	require.NoError(t, d.ReconcileConsumers(ctx, config, true))
	err = r.syncChannel(ctx, nc, true)
	requeue, _ := controller.IsRequeueKey(err)
	require.True(t, requeue, "expected deletion retry, got %v", err)
	current, err := r.clientSet.MessagingV1alpha1().NatsJetStreamChannels(testNS).Get(ctx, ncName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, current.Status.Subscribers, 1)
	require.Equal(t, subscriber1UID, current.Status.Subscribers[0].UID)
	require.Equal(t, corev1.ConditionTrue, current.Status.Subscribers[0].Ready)
	require.NoError(t, r.FinalizeKind(ctx, nc))
}
