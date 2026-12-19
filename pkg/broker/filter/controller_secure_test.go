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
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/kelseyhightower/envconfig"
	natsserver "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	fakekubeclient "knative.dev/pkg/client/injection/kube/client/fake"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/injection"
	"knative.dev/pkg/logging"

	eventingfake "knative.dev/eventing/pkg/client/clientset/versioned/fake"
	eventinginformers "knative.dev/eventing/pkg/client/informers/externalversions"
	brokerinformer "knative.dev/eventing/pkg/client/injection/informers/eventing/v1/broker"
	triggerinformer "knative.dev/eventing/pkg/client/injection/informers/eventing/v1/trigger"

	"knative.dev/eventing-natss/pkg/broker/constants"
)

func TestNewControllerUsesNATSConfigSnapshotAndSystemSecret(t *testing.T) {
	t.Setenv("SYSTEM_NAMESPACE", "knative-eventing")
	t.Setenv("POD_NAME", "filter-test")
	t.Setenv("CONTAINER_NAME", "filter")
	t.Setenv("BROKER_NAME", "broker")
	t.Setenv("BROKER_NAMESPACE", "tenant")
	t.Setenv("STREAM_NAME", "broker-stream")

	server := natsserver.RunRandClientPortServer()
	defer server.Shutdown()
	userKey, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	userSeed, err := userKey.Seed()
	if err != nil {
		t.Fatal(err)
	}
	credentialFile := []byte(fmt.Sprintf(`-----BEGIN NATS USER JWT-----
test.jwt.value
------END NATS USER JWT------

-----BEGIN USER NKEY SEED-----
%s
------END USER NKEY SEED------
`, userSeed))
	t.Setenv("NATS_URL", "://invalid")
	t.Setenv("NATS_CONFIG", fmt.Sprintf(`{
  "url": %q,
  "auth": {
    "credentialFile": {
      "secret": {"name": "nats-credentials", "key": "custom.creds"}
    }
  }
}`, server.ClientURL()))

	ctx := logging.WithLogger(context.Background(), zap.NewNop().Sugar())
	ctx = injection.WithNamespaceScope(ctx, "tenant")
	ctx, kubeClient := fakekubeclient.With(ctx,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "nats-credentials",
				Namespace: "knative-eventing",
			},
			Data: map[string][]byte{"custom.creds": credentialFile},
		},
	)

	eventingFactory := eventinginformers.NewSharedInformerFactory(eventingfake.NewSimpleClientset(), 0)
	ctx = context.WithValue(ctx, brokerinformer.Key{}, eventingFactory.Eventing().V1().Brokers())
	ctx = context.WithValue(ctx, triggerinformer.Key{}, eventingFactory.Eventing().V1().Triggers())

	runtime := NewRuntime(ctx)
	runtime.NewController(ctx, nil)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := runtime.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Runtime.Shutdown() = %v", err)
	}

	var configMapActions []clienttesting.Action
	for _, action := range kubeClient.Actions() {
		if action.GetResource().Resource == "configmaps" {
			configMapActions = append(configMapActions, action)
		}
	}
	if len(configMapActions) != 0 {
		t.Fatalf("ConfigMap actions = %#v, want none for an injected NATS_CONFIG snapshot", configMapActions)
	}

	var secretGets []clienttesting.GetAction
	for _, action := range kubeClient.Actions() {
		if action.Matches("get", "secrets") {
			secretGets = append(secretGets, action.(clienttesting.GetAction))
		}
	}
	if len(secretGets) != 1 {
		t.Fatalf("Secret get actions = %#v, want exactly one", secretGets)
	}
	if got, want := secretGets[0].GetNamespace(), "knative-eventing"; got != want {
		t.Errorf("Secret namespace = %q, want %q", got, want)
	}
	if got, want := secretGets[0].GetName(), "nats-credentials"; got != want {
		t.Errorf("Secret name = %q, want %q", got, want)
	}
}

func TestConnectFilterNATSRejectsInvalidConfig(t *testing.T) {
	t.Setenv("SYSTEM_NAMESPACE", "knative-eventing")
	ctx, _ := fakekubeclient.With(context.Background())
	server := natsserver.RunRandClientPortServer()
	defer server.Shutdown()
	for _, test := range []struct {
		name string
		env  envConfig
	}{
		{name: "missing both"},
		{name: "malformed snapshot with valid legacy URL", env: envConfig{NatsURL: ptr.To(server.ClientURL()), NatsConfig: "{"}},
		{
			name: "missing referenced Secret with valid legacy URL",
			env: envConfig{
				NatsURL:    ptr.To(server.ClientURL()),
				NatsConfig: fmt.Sprintf(`{"url":%q,"auth":{"credentialFile":{"secret":{"name":"missing"}}}}`, server.ClientURL()),
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn, err := connectFilterNATS(ctx, &test.env)
			if err == nil {
				conn.Close()
				t.Fatal("connected despite invalid configuration")
			}
		})
	}
}

func TestFilterNATSFailsLivenessAfterFetchAndExhaustingReconnects(t *testing.T) {
	t.Setenv("SYSTEM_NAMESPACE", "knative-eventing")
	ctx, _ := fakekubeclient.With(context.Background())
	opts := natsserver.DefaultTestOptions
	opts.Port, opts.JetStream, opts.StoreDir = -1, true, t.TempDir()
	server := natsserver.RunServer(&opts)
	defer server.Shutdown()
	conn, err := connectFilterNATS(ctx, &envConfig{NatsConfig: fmt.Sprintf(`{
  "url": %q,
  "connOpts": {
    "retryOnFailedConnect": true,
    "maxReconnects": 2,
    "reconnectWaitMilliseconds": 10,
    "reconnectJitterMilliseconds": 5,
    "reconnectJitterTLSMilliseconds": 25
  }
}`, server.ClientURL())})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A custom delay bypasses both jitter settings in nats.go.
	if conn.Opts.CustomReconnectDelayCB != nil ||
		conn.Opts.ReconnectJitter != 5*time.Millisecond ||
		conn.Opts.ReconnectJitterTLS != 25*time.Millisecond {
		t.Error("filter should use the native NATS reconnect delay with the configured jitter")
	}
	if !conn.Opts.NoCallbacksAfterClientClose {
		t.Error("a client-initiated drain must not report a terminal connection error")
	}
	runtime := NewRuntime(ctx)
	runtime.Attach(nil, conn)
	js, err := conn.JetStream()
	require.NoError(t, err)
	_, err = js.AddStream(&nats.StreamConfig{Name: "events", Storage: nats.MemoryStorage})
	require.NoError(t, err)
	sub, err := js.PullSubscribe("events", "filter")
	require.NoError(t, err)
	_, err = js.Publish("events", []byte("event"))
	require.NoError(t, err)
	msgs, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.NoError(t, msgs[0].AckSync())

	server.Shutdown()
	require.Eventually(t, conn.IsClosed, 3*time.Second, 10*time.Millisecond)
	if got := runtimeProbeStatus(runtime.LivenessHandler()); got != http.StatusInternalServerError {
		t.Errorf("liveness after reconnect attempts = %d, want %d", got, http.StatusInternalServerError)
	}
}

func TestFilterResyncsSkippedTriggersWhenItsBrokerBecomesReady(t *testing.T) {
	var resyncs int
	scope := BrokerScope{Namespace: testNamespace, Name: testBrokerName}
	handler := scope.brokerReadyHandler(func() { resyncs++ })
	unready := newTestBroker(testNamespace, testBrokerName, constants.BrokerClassName)
	ready := newReadyTestBroker(testNamespace, testBrokerName, constants.BrokerClassName)
	handler.OnAdd(newReadyTestBroker(testNamespace, "other", constants.BrokerClassName), false)
	handler.OnUpdate(ready, unready)
	if resyncs != 0 {
		t.Fatal("resynced Triggers before the assigned Broker recovered")
	}
	handler.OnUpdate(unready, ready)
	handler.OnUpdate(ready, ready.DeepCopy())
	if resyncs != 1 {
		t.Errorf("got %d resyncs, want one on recovery", resyncs)
	}
}

func TestFilterRequeuesTriggerDuringInitialNATSRetry(t *testing.T) {
	t.Setenv("SYSTEM_NAMESPACE", "knative-eventing")
	ctx, _ := fakekubeclient.With(context.Background())
	server := natsserver.RunRandClientPortServer()
	url := server.ClientURL()
	server.Shutdown()
	conn, err := connectFilterNATS(ctx, &envConfig{NatsConfig: fmt.Sprintf(
		`{"url":%q,"connOpts":{"retryOnFailedConnect":true,"maxReconnects":-1}}`, url)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	brokers := newFakeBrokerLister()
	brokers.addBroker(newReadyTestBroker(testNamespace, testBrokerName, constants.BrokerClassName))
	r := &FilterReconciler{
		logger:          logging.FromContext(ctx),
		brokerLister:    brokers,
		consumerManager: withLifecycleState(&ConsumerManager{conn: conn, ctx: ctx, logger: logging.FromContext(ctx)}),
	}
	trigger := newTestTriggerWithSubscriber(testNamespace, testTriggerName, testBrokerName, "http://subscriber.example")
	err = r.ReconcileTrigger(ctx, trigger)
	if ok, delay := controller.IsRequeueKey(err); !ok || delay <= 0 || delay > time.Second {
		t.Errorf("ReconcileTrigger() = %v, want a bounded retry while connecting", err)
	}

	handler := newTestHandler(t, ctx, "http://old.example", "")
	defer handler.Cleanup()
	r.consumerManager.subscriptions[string(trigger.UID)] = &TriggerSubscription{trigger: trigger, handler: handler}
	// The Trigger controller also defers consumer updates until the Broker
	// is ready. Keep the last coherent configuration until the resync.
	brokers.addBroker(newTestBroker(testNamespace, testBrokerName, constants.BrokerClassName))
	require.NoError(t, r.ReconcileTrigger(ctx, trigger))
	require.Equal(t, "http://old.example", snapshotHandlerConfig(t, handler).subscriber.URL.String())

	brokers.addBroker(newReadyTestBroker(testNamespace, testBrokerName, constants.BrokerClassName))
	if err := r.ReconcileTrigger(ctx, trigger); err != nil {
		t.Fatalf("update existing subscription while reconnecting: %v", err)
	}
	if got := snapshotHandlerConfig(t, handler).subscriber.URL.String(); got != trigger.Status.SubscriberURI.String() {
		t.Errorf("subscriber = %q, want %q", got, trigger.Status.SubscriberURI)
	}
	require.ErrorIs(t, drainNATS(ctx, conn), nats.ErrConnectionReconnecting)
	require.True(t, conn.IsClosed())
}

func TestFetchLoopPausesUntilNATSRecovers(t *testing.T) {
	ctx := contextWithFakeKube(t)
	server := natsserver.RunRandClientPortServer()
	opts := natsserver.DefaultTestOptions
	opts.Port = server.Addr().(*net.TCPAddr).Port
	conn, err := nats.Connect(server.ClientURL(), nats.MaxReconnects(-1), nats.ReconnectWait(50*time.Millisecond))
	server.Shutdown()
	require.NoError(t, err)
	defer conn.Close()
	require.Eventually(t, conn.IsReconnecting, time.Second, time.Millisecond)

	sub := &partialBatchPullSubscription{fetchStarted: make(chan struct{}), fetchEnded: make(chan error, 1)}
	ts := &TriggerSubscription{
		subscription: sub, dispatchCtx: ctx, fetchBatchSize: 1, maxConcurrency: 1, fetchTimeout: time.Hour,
	}
	startFetchLoop(&ConsumerManager{conn: conn, logger: logging.FromContext(ctx)}, ts)
	defer func() {
		ts.cancel()
		receiveWithin(t, ts.done, "fetch loop failed to stop")
	}()
	select {
	case <-sub.fetchStarted:
		t.Fatal("issued a pull request while reconnecting")
	case <-time.After(2 * DefaultFetchTimeout):
	}
	recovered := natsserver.RunServer(&opts)
	defer recovered.Shutdown()
	receiveWithin(t, sub.fetchStarted, "fetch loop did not resume after reconnect")
}

func TestEmptyLegacyNATSURLSelectsDefaultServer(t *testing.T) {
	t.Setenv("POD_NAME", "filter-test")
	t.Setenv("CONTAINER_NAME", "filter")
	t.Setenv("NATS_URL", "")
	var env envConfig
	if err := envconfig.Process("", &env); err != nil {
		t.Fatal(err)
	}
	if env.NatsURL == nil || *env.NatsURL != "" {
		t.Error("an explicitly empty NATS_URL must reach the default URL path")
	}
}

func TestConnectFilterNATSLegacyURLDoesNotRequireKubeClient(t *testing.T) {
	server := natsserver.RunRandClientPortServer()
	defer server.Shutdown()

	// Intentionally do not inject a Kubernetes client. A URL-only filter is a
	// supported compatibility path and has no Secret references to resolve.
	connection, err := connectFilterNATS(context.Background(), &envConfig{NatsURL: ptr.To(server.ClientURL())})
	if err != nil {
		t.Fatalf("connectFilterNATS() = %v", err)
	}
	defer connection.Close()
	if !connection.IsConnected() {
		t.Error("URL-only filter did not establish a NATS connection")
	}
}
