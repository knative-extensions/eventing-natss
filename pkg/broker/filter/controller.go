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
	"time"

	"github.com/kelseyhightower/envconfig"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
	"k8s.io/client-go/tools/cache"

	kubeclient "knative.dev/pkg/client/injection/kube/client"
	"knative.dev/pkg/configmap"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/logging"
	"knative.dev/pkg/system"

	eventingv1 "knative.dev/eventing/pkg/apis/eventing/v1"
	brokerinformer "knative.dev/eventing/pkg/client/injection/informers/eventing/v1/broker"
	triggerinformer "knative.dev/eventing/pkg/client/injection/informers/eventing/v1/trigger"

	commonnats "knative.dev/eventing-natss/pkg/common/nats"
)

type envConfig struct {
	PodName        string        `envconfig:"POD_NAME" required:"true"`
	ContainerName  string        `envconfig:"CONTAINER_NAME" required:"true"`
	NatsURL        *string       `envconfig:"NATS_URL"`
	NatsConfig     string        `envconfig:"NATS_CONFIG"`
	FetchBatchSize int           `envconfig:"CONSUMER_FETCH_BATCH_SIZE" default:"0"`
	FetchTimeout   time.Duration `envconfig:"CONSUMER_FETCH_TIMEOUT" default:"0"`
	MaxConcurrency int           `envconfig:"CONSUMER_MAX_CONCURRENCY" default:"0"`
}

// NewController creates a filter controller whose data-plane resources are
// owned and shut down by this Runtime.
func (r *Runtime) NewController(ctx context.Context, _ configmap.Watcher) *controller.Impl {
	logger := logging.FromContext(ctx)

	env := &envConfig{}
	if err := envconfig.Process("", env); err != nil {
		logger.Fatalw("Failed to process environment variables", zap.Error(err))
	}
	scope, err := BrokerScopeFromEnv()
	if err != nil {
		logger.Fatalw("Failed to configure Broker scope", zap.Error(err))
	}

	natsConn, err := connectFilterNATS(ctx, env)
	if err != nil {
		logger.Fatalw("Failed to create NATS connection", zap.Error(err))
	}

	// Create JetStream context
	js, err := natsConn.JetStream()
	if err != nil {
		logger.Fatalw("Failed to create JetStream context", zap.Error(err))
	}

	// Get informers
	triggerInformer := triggerinformer.Get(ctx)
	brokerInformer := brokerinformer.Get(ctx)

	// Create consumer manager with optional configuration from environment
	consumerConfig := &ConsumerManagerConfig{
		FetchBatchSize: env.FetchBatchSize,
		FetchTimeout:   env.FetchTimeout,
		MaxConcurrency: env.MaxConcurrency,
	}
	consumerManager := NewConsumerManager(ctx, natsConn, js, consumerConfig)
	r.Attach(consumerManager, natsConn)

	// Create filter reconciler
	reconciler := NewFilterReconciler(
		ctx,
		triggerInformer.Lister(),
		brokerInformer.Lister(),
		consumerManager,
	)
	reconciler.brokerScope = &scope

	// Create controller using the filter reconciler which implements
	// reconciler.Interface via its Reconcile(ctx, key) method.
	impl := controller.NewContext(ctx, reconciler, controller.ControllerOptions{
		WorkQueueName: "NatsJetStreamBrokerFilter",
		Logger:        logger,
	})

	// Reconcile same-name replacements even when they reference another Broker,
	// so the previous subscription is removed.
	triggerInformer.Informer().AddEventHandler(controller.HandleAll(impl.Enqueue))

	// A Trigger skipped while its Broker was unready may never change again.
	brokerInformer.Informer().AddEventHandler(scope.brokerReadyHandler(func() {
		impl.FilteredGlobalResync(func(obj any) bool {
			trigger, ok := obj.(*eventingv1.Trigger)
			return ok && scope.owns(trigger)
		}, triggerInformer.Informer())
	}))

	logger.Info("Filter controller initialized")
	return impl
}

func (s BrokerScope) brokerReadyHandler(resync func()) cache.ResourceEventHandler {
	return cache.FilteringResourceEventHandler{
		FilterFunc: func(obj any) bool {
			b, ok := obj.(*eventingv1.Broker)
			return ok && b.Namespace == s.Namespace && b.Name == s.Name && b.IsReady()
		},
		Handler: cache.ResourceEventHandlerFuncs{AddFunc: func(any) { resync() }},
	}
}

func connectFilterNATS(ctx context.Context, env *envConfig) (*nats.Conn, error) {
	// Preserve the public URL-only controller contract for manually managed
	// filters. This path intentionally needs no Kubernetes Secret client.
	if env.NatsConfig == "" {
		if env.NatsURL == nil {
			return nil, fmt.Errorf("one of NATS_CONFIG or NATS_URL is required")
		}
		return commonnats.NewNatsConnFromURL(ctx, *env.NatsURL)
	}

	config, err := commonnats.ParseEventingNatsConfig(env.NatsConfig)
	if err != nil {
		return nil, err
	}
	// The informer scope is the Broker namespace. NATS Secrets belong to the system namespace.
	secrets := kubeclient.Get(ctx).CoreV1().Secrets(system.Namespace())
	logger := logging.FromContext(ctx)
	return commonnats.NewNatsConnWithSecrets(ctx, config, secrets,
		nats.Name("natsjs broker filter"),
		nats.ClosedHandler(func(conn *nats.Conn) {
			logger.Errorw("NATS connection closed unexpectedly", zap.Error(conn.LastError()))
		}),
	)
}
