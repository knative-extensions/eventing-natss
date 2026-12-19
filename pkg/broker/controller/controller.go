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

package controller

import (
	"context"
	"encoding/json"

	"github.com/kelseyhightower/envconfig"
	"go.uber.org/zap"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/client-go/tools/cache"

	"k8s.io/apimachinery/pkg/types"
	kubeclient "knative.dev/pkg/client/injection/kube/client"
	"knative.dev/pkg/configmap"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/logging"
	pkgreconciler "knative.dev/pkg/reconciler"
	"knative.dev/pkg/resolver"
	"knative.dev/pkg/tracker"

	eventingv1 "knative.dev/eventing/pkg/apis/eventing/v1"
	"knative.dev/eventing/pkg/client/injection/reconciler/eventing/v1/broker"

	brokerinformer "knative.dev/eventing/pkg/client/injection/informers/eventing/v1/broker"
	triggerinformer "knative.dev/eventing/pkg/client/injection/informers/eventing/v1/trigger"
	deploymentinformer "knative.dev/pkg/client/injection/kube/informers/apps/v1/deployment"
	configmapinformer "knative.dev/pkg/client/injection/kube/informers/core/v1/configmap"
	serviceinformer "knative.dev/pkg/client/injection/kube/informers/core/v1/service"

	"knative.dev/eventing-natss/pkg/broker/constants"
	"knative.dev/eventing-natss/pkg/broker/contract"
	"knative.dev/eventing-natss/pkg/common/configloader/fsloader"
	commonnats "knative.dev/eventing-natss/pkg/common/nats"
)

const (
	// ComponentName is the name of this controller component
	ComponentName = "natsjs-broker-controller"
)

// envConfig holds configuration from environment variables
type envConfig struct {
	// Filter image for per-broker filter deployments
	FilterImage          string `envconfig:"BROKER_FILTER_IMAGE" required:"true"`
	FilterServiceAccount string `envconfig:"BROKER_FILTER_SERVICE_ACCOUNT" default:"natsjetstream-broker-dataplane"`

	// Shared ingress service configuration
	IngressServiceName string `envconfig:"INGRESS_SERVICE_NAME" default:"nats-broker-ingress"`
	IngressNamespace   string `envconfig:"INGRESS_NAMESPACE" default:"knative-eventing"`
}

// NewController creates a new controller for the NATS JetStream Broker
func NewController(
	ctx context.Context,
	cmw configmap.Watcher,
) *controller.Impl {
	logger := logging.FromContext(ctx)

	// Load environment configuration
	var env envConfig
	if err := envconfig.Process("", &env); err != nil {
		logger.Fatalw("Failed to process environment variables", zap.Error(err))
	}

	logger.Infow("Broker controller configuration",
		zap.String("filter_image", env.FilterImage),
		zap.String("filter_service_account", env.FilterServiceAccount),
		zap.String("ingress_service_name", env.IngressServiceName),
		zap.String("ingress_namespace", env.IngressNamespace),
	)

	// Get the config loader from context
	fsLoader, err := fsloader.Get(ctx)
	if err != nil {
		logger.Fatalw("Failed to get ConfigmapLoader from context", zap.Error(err))
	}

	// Load NATS configuration from mounted ConfigMap
	configMap, err := fsLoader(constants.SettingsConfigMapMountPath)
	if err != nil {
		logger.Fatalw("Failed to load NATS configmap", zap.Error(err))
	}

	// Parse NATS configuration
	natsConfig, err := commonnats.LoadEventingNatsConfig(configMap)
	if err != nil {
		logger.Fatalw("Failed to parse NATS configuration", zap.Error(err))
	}

	// Create NATS connection
	natsConn, err := commonnats.NewNatsConn(ctx, natsConfig)
	if err != nil {
		logger.Fatalw("Failed to create NATS connection", zap.Error(err))
	}

	// Create JetStream context
	js, err := natsConn.JetStream()
	if err != nil {
		logger.Fatalw("Failed to create JetStream context", zap.Error(err))
	}
	natsConfigJSON, err := json.Marshal(natsConfig)
	if err != nil {
		logger.Fatalw("Failed to serialize NATS configuration for filters", zap.Error(err))
	}

	// Get informers
	brokerInformer := brokerinformer.Get(ctx)
	triggerInformer := triggerinformer.Get(ctx)
	deploymentInformer := deploymentinformer.Get(ctx)
	serviceInformer := serviceinformer.Get(ctx)
	configMapInformer := configmapinformer.Get(ctx)
	brokerConfigInformer := getBrokerConfigInformer(ctx)

	// Create contract manager for shared ingress
	contractManager := contract.NewManager(
		kubeclient.Get(ctx),
		configMapInformer.Lister(),
	)

	// Create reconciler
	r := &Reconciler{
		kubeClientSet: kubeclient.Get(ctx),

		deploymentLister: deploymentInformer.Lister(),
		serviceLister:    serviceInformer.Lister(),
		triggerLister:    triggerInformer.Lister(),

		brokerConfigLister: cache.NewGenericLister(brokerConfigInformer.GetIndexer(), brokerConfigGVR.GroupResource()),

		contractManager: contractManager,

		js: js,

		natsURL:        natsConfig.URL,
		natsConfigJSON: string(natsConfigJSON),

		filterImage:          env.FilterImage,
		filterServiceAccount: env.FilterServiceAccount,

		ingressServiceName: env.IngressServiceName,
		ingressNamespace:   env.IngressNamespace,
	}

	// Create controller implementation
	impl := broker.NewImpl(ctx, r, constants.BrokerClassName)
	r.tracker = impl.Tracker

	// Create URI resolver for resolving the dead letter sink address
	r.uriResolver = resolver.NewURIResolverFromTracker(ctx, impl.Tracker)

	// Set up event handlers for Broker resources
	brokerClass := pkgreconciler.AnnotationFilterFunc(broker.ClassAnnotationKey, constants.BrokerClassName, false /*allowUnset*/)
	brokerInformer.Informer().AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: brokerClass,
		Handler:    controller.HandleAll(impl.Enqueue),
	})

	// Reconcile brokers when their referenced configuration changes.
	brokerConfigInformer.AddEventHandler(controller.HandleAll(enqueueBrokersOfBrokerConfig(impl.Tracker)))

	// Watch deployments owned by brokers (for filter deployments)
	deploymentInformer.Informer().AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: controller.FilterControllerGK(eventingv1.Kind("Broker")),
		Handler:    controller.HandleAll(impl.EnqueueControllerOf),
	})

	// The shared ingress has no Broker owner. Its readiness affects every NATS Broker.
	deploymentInformer.Informer().AddEventHandler(ingressAvailabilityHandler(env.IngressNamespace, env.IngressServiceName, func() {
		impl.FilteredGlobalResync(brokerClass, brokerInformer.Informer())
	}))

	// Watch services owned by brokers (for filter services)
	serviceInformer.Informer().AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: controller.FilterControllerGK(eventingv1.Kind("Broker")),
		Handler:    controller.HandleAll(impl.EnqueueControllerOf),
	})

	// Watch Triggers so a broker is re-reconciled when a trigger referencing it
	// is added or removed — this is what creates/deletes the per-broker filter.
	triggerInformer.Informer().AddEventHandler(controller.HandleAll(enqueueBrokerOfTrigger(impl.EnqueueKey)))

	logger.Info("NATS JetStream Broker controller initialized")

	return impl
}

// Crossing the zero-ready-replicas threshold is an add or delete for the
// filtered handler. Scaling a healthy Deployment doesn't require a resync.
func ingressAvailabilityHandler(namespace, name string, resync func()) cache.ResourceEventHandler {
	return cache.FilteringResourceEventHandler{
		FilterFunc: func(obj any) bool {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			d, ok := obj.(*appsv1.Deployment)
			return ok && d.Namespace == namespace && d.Name == name && d.Status.ReadyReplicas > 0
		},
		Handler: cache.ResourceEventHandlerFuncs{
			AddFunc:    func(any) { resync() },
			DeleteFunc: func(any) { resync() },
		},
	}
}

// enqueueBrokersOfBrokerConfig returns a handler that enqueues the brokers
// tracking a changed NatsJetStreamBrokerConfig. The tracker matches references
// by TypeMeta, so it is supplied here. Handles delete tombstones.
func enqueueBrokersOfBrokerConfig(t tracker.Interface) controller.Callback {
	return controller.EnsureTypeMeta(t.OnChanged, brokerConfigGVK)
}

// enqueueBrokerOfTrigger returns a handler that enqueues the broker referenced
// by a trigger. Enqueuing a broker of another class is a harmless no-op since
// ReconcileKind only runs for our broker class. Handles delete tombstones.
func enqueueBrokerOfTrigger(enqueue func(types.NamespacedName)) func(obj interface{}) {
	return func(obj interface{}) {
		if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = tombstone.Obj
		}
		trigger, ok := obj.(*eventingv1.Trigger)
		if !ok || trigger.Spec.Broker == "" {
			return
		}
		enqueue(types.NamespacedName{Namespace: trigger.Namespace, Name: trigger.Spec.Broker})
	}
}
