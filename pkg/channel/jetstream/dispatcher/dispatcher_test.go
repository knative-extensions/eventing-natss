/*
Copyright 2022 The Knative Authors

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
	nethttp "net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/types"
	"knative.dev/eventing/pkg/eventingtls"
	"knative.dev/eventing/pkg/observability"
	"knative.dev/pkg/apis"

	cloudevents "github.com/cloudevents/sdk-go/v2"

	"knative.dev/eventing/pkg/channel/fanout"
	"knative.dev/eventing/pkg/kncloudevents"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	dispatchertesting "knative.dev/eventing-natss/pkg/channel/jetstream/dispatcher/testing"
	"knative.dev/eventing-natss/pkg/client/injection/client"
	fakeclientset "knative.dev/eventing-natss/pkg/client/injection/client/fake"
	reconcilertesting "knative.dev/eventing-natss/pkg/reconciler/testing"
	messagingv1client "knative.dev/eventing/pkg/client/injection/client"
	fakeeventingclient "knative.dev/eventing/pkg/client/injection/client/fake"
	fakekubeclient "knative.dev/pkg/client/injection/kube/client/fake"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/logging"
	logtesting "knative.dev/pkg/logging/testing"

	"knative.dev/eventing-natss/pkg/apis/messaging/v1alpha1"
	"knative.dev/eventing-natss/pkg/channel/jetstream/utils"
	"knative.dev/eventing/pkg/channel"
)

func TestDispatcher_RegisterChannelHost(t *testing.T) {
	nc := reconcilertesting.NewNatsJetStreamChannel(testNS, ncName)
	config := createChannelConfig(nc)

	d := &Dispatcher{}

	err := d.RegisterChannelHost(*config)
	if err != nil {
		t.Fatal(err)
	}
}

func TestDispatcher_Start(t *testing.T) {
	ctx := logging.WithLogger(context.Background(), logtesting.TestLogger(t))

	s := dispatchertesting.RunBasicJetstreamServer()
	defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s)
	_, js := dispatchertesting.JsClient(t, s)
	streamConfig := buildStreamConfig("test", utils.PublishSubjectName(testNS, ncName), nil)
	_, err := js.AddStream(streamConfig)
	require.NoError(t, err)

	ls := reconcilertesting.NewListers([]runtime.Object{})

	ctx, _ = fakekubeclient.With(ctx, ls.GetKubeObjects()...)
	ctx, _ = fakeeventingclient.With(ctx, ls.GetEventingObjects()...)
	ctx, _ = fakeclientset.With(ctx, ls.GetNatssObjects()...)

	eventRecorder := record.NewFakeRecorder(10)
	ctx = controller.WithEventRecorder(ctx, eventRecorder)

	d, err := NewDispatcher(ctx, NatsDispatcherArgs{
		JetStream:           js,
		SubjectFunc:         utils.PublishSubjectName,
		ConsumerNameFunc:    utils.ConsumerName,
		ConsumerSubjectFunc: utils.ConsumerSubjectName,
		PodName:             "test",
		ContainerName:       "test",
	})
	require.NoError(t, err)

	event := cloudevents.NewEvent(cloudevents.VersionV1)
	event.SetID(uuid.New().String())
	event.SetType("testtype")
	event.SetSource("testsource")
	_ = event.SetData(cloudevents.ApplicationJSON, "{\"destination\":1}")

	err = d.messageReceiver(ctx, channel.ChannelReference{
		Namespace: testNS, Name: ncName,
	}, event, nethttp.Header{})
	require.NoError(t, err)
}

func TestDispatcher_ReconcileConsumers(t *testing.T) {
	ctx := logging.WithLogger(context.Background(), logtesting.TestLogger(t))

	s := dispatchertesting.RunBasicJetstreamServer()
	defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s)
	_, js := dispatchertesting.JsClient(t, s)

	ls := reconcilertesting.NewListers([]runtime.Object{})

	ctx, _ = fakekubeclient.With(ctx, ls.GetKubeObjects()...)
	ctx, _ = fakeeventingclient.With(ctx, ls.GetEventingObjects()...)
	ctx, _ = fakeclientset.With(ctx, ls.GetNatssObjects()...)

	eventRecorder := record.NewFakeRecorder(10)
	ctx = controller.WithEventRecorder(ctx, eventRecorder)

	nc := reconcilertesting.NewNatsJetStreamChannel(testNS, ncName, reconcilertesting.WithNatsJetStreamChannelSubscribers(subscribers))
	sub := fanout.Subscription{
		RetryConfig: &kncloudevents.RetryConfig{
			RequestTimeout: time.Second,
			RetryMax:       1,
		},
	}
	config := createChannelConfig(nc, Subscription{
		UID:          subscriber1UID,
		Subscription: sub,
	})

	d, err := NewDispatcher(ctx, NatsDispatcherArgs{
		JetStream:           js,
		SubjectFunc:         utils.PublishSubjectName,
		ConsumerNameFunc:    utils.ConsumerName,
		ConsumerSubjectFunc: utils.ConsumerSubjectName,
		PodName:             "test",
		ContainerName:       "test",
	})
	require.NoError(t, err)

	reconciler := &Reconciler{
		skipOrphanedSubscriptions: false,
		msgingClient:              messagingv1client.Get(ctx),
		clientSet:                 client.Get(ctx),
		js:                        js,
		dispatcher:                d,
		streamNameFunc:            utils.StreamName,
		consumerNameFunc:          utils.ConsumerName,
	}
	_ = reconciler.reconcileStream(ctx, nc)

	err = d.ReconcileConsumers(ctx, *config, true)
	if err != nil {
		t.Fatal(err)
	}

	configNew := createChannelConfig(nc, Subscription{
		UID: subscriber1UID,
	}, Subscription{
		UID: subscriber2UID,
	})

	err = d.ReconcileConsumers(ctx, *configNew, true)
	if err != nil {
		t.Fatal(err)
	}
}

func createChannelConfig(nc *v1alpha1.NatsJetStreamChannel, subs ...Subscription) *ChannelConfig {
	if subs == nil {
		subs = []Subscription{}
	}
	return &ChannelConfig{
		ChannelReference: channel.ChannelReference{
			Namespace: nc.Namespace,
			Name:      nc.Name,
		},
		StreamName:             utils.StreamName(nc),
		HostName:               "a.b.c.d",
		ConsumerConfigTemplate: nc.Spec.ConsumerConfigTemplate,
		Subscriptions:          subs,
	}
}

func TestPushDeliveryLabelsIdentifyChannel(t *testing.T) {
	s := dispatchertesting.RunBasicJetstreamServer()
	defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s)
	conn, js := dispatchertesting.JsClient(t, s)
	defer conn.Close()
	_, err := js.AddStream(&nats.StreamConfig{Name: "ORDERS", Subjects: []string{"orders"}, Storage: nats.MemoryStorage})
	require.NoError(t, err)
	target := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.WriteHeader(nethttp.StatusAccepted)
	}))
	defer target.Close()
	labeler := &otelhttp.Labeler{}
	ctx := otelhttp.ContextWithLabeler(logging.WithLogger(t.Context(), zap.NewNop().Sugar()), labeler)
	d := &Dispatcher{js: js, dispatcher: kncloudevents.NewDispatcher(eventingtls.ClientConfig{}, nil),
		consumerNameFunc: utils.ConsumerName, consumerSubjectFunc: utils.ConsumerSubjectName, consumers: make(map[types.UID]Consumer)}
	config := ChannelConfig{StreamName: "ORDERS", ChannelReference: channel.ChannelReference{Name: "orders", Namespace: "store"}}
	sub := Subscription{UID: "worker"}
	sub.Subscriber.URL, err = apis.ParseURL(target.URL)
	require.NoError(t, err)
	_, err = d.subscribe(ctx, config, sub, true)
	require.NoError(t, err)
	defer d.consumers[sub.UID].Close() //nolint:errcheck
	_, err = js.Publish("orders", []byte(`{"specversion":"1.0","id":"1","type":"test","source":"/test"}`))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		info, err := js.ConsumerInfo(config.StreamName, utils.ConsumerName(string(sub.UID)))
		return err == nil && info.AckFloor.Stream == 1
	}, 3*time.Second, 10*time.Millisecond)
	require.Contains(t, labeler.Get(), observability.ChannelName.With(config.Name))
	require.Contains(t, labeler.Get(), observability.ChannelNamespace.With(config.Namespace))
}
