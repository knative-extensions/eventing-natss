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

package resources

import (
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"knative.dev/pkg/kmap"
	"knative.dev/pkg/kmeta"
	"knative.dev/pkg/system"

	eventingv1 "knative.dev/eventing/pkg/apis/eventing/v1"

	eventingv1alpha1 "knative.dev/eventing-natss/pkg/apis/eventing/v1alpha1"
	"knative.dev/eventing-natss/pkg/broker/constants"
)

const (
	// FilterPortNumber is the port number for filter HTTP traffic
	FilterPortNumber = 8080
)

// FilterArgs contains arguments for creating filter resources
type FilterArgs struct {
	Broker             *eventingv1.Broker
	Image              string
	ServiceAccountName string
	StreamName         string
	NatsURL            string
	NatsConfigJSON     string
	Template           *eventingv1alpha1.DeploymentTemplate
}

// MakeFilterDeployment creates a Deployment for the broker filter
func MakeFilterDeployment(args *FilterArgs) *appsv1.Deployment {
	broker := args.Broker
	name := FilterName(broker.Name)
	labels := FilterLabels(broker.Name)

	// Default replicas
	replicas := int32(1)

	// Deployment labels and annotations
	deploymentLabels := labels
	var deploymentAnnotations map[string]string

	// Pod labels and annotations
	podLabels := labels
	var podAnnotations map[string]string

	// Pod spec customization
	var nodeSelector map[string]string
	var affinity *corev1.Affinity
	var topologySpreadConstraints []corev1.TopologySpreadConstraint
	var resources corev1.ResourceRequirements

	// Apply template if provided
	if args.Template != nil {
		if args.Template.Replicas != nil {
			replicas = *args.Template.Replicas
		}
		if args.Template.Annotations != nil {
			deploymentAnnotations = args.Template.Annotations
		}
		if args.Template.Labels != nil {
			deploymentLabels = kmap.Union(args.Template.Labels, labels)
		}
		if args.Template.PodAnnotations != nil {
			podAnnotations = args.Template.PodAnnotations
		}
		if args.Template.PodLabels != nil {
			podLabels = kmap.Union(args.Template.PodLabels, labels)
		}
		if args.Template.NodeSelector != nil {
			nodeSelector = args.Template.NodeSelector
		}
		if args.Template.Affinity != nil {
			affinity = args.Template.Affinity
		}
		if args.Template.TopologySpreadConstraints != nil {
			topologySpreadConstraints = args.Template.TopologySpreadConstraints
		}
		resources = args.Template.Resources
	}

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       broker.Namespace,
			Labels:          deploymentLabels,
			Annotations:     deploymentAnnotations,
			OwnerReferences: []metav1.OwnerReference{*kmeta.NewControllerRef(broker)},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      podLabels,
					Annotations: podAnnotations,
				},
				Spec: corev1.PodSpec{
					ServiceAccountName:            args.ServiceAccountName,
					TerminationGracePeriodSeconds: ptr.To(int64(constants.FilterTerminationGracePeriod.Seconds())),
					NodeSelector:                  nodeSelector,
					Affinity:                      affinity,
					TopologySpreadConstraints:     topologySpreadConstraints,
					Containers: []corev1.Container{
						{
							Name:      FilterContainerName,
							Image:     args.Image,
							Env:       makeFilterEnv(args),
							Resources: resources,
							Ports: []corev1.ContainerPort{
								{
									Name:          IngressPortName,
									ContainerPort: FilterPortNumber,
									Protocol:      corev1.ProtocolTCP,
								},
								{
									Name:          MetricsPortName,
									ContainerPort: MetricsPortNumber,
									Protocol:      corev1.ProtocolTCP,
								},
							},
							LivenessProbe:  httpProbe("/health"),
							ReadinessProbe: httpProbe("/readiness"),
						},
					},
				},
			},
		},
	}
}

// MakeFilterService creates a Service for the broker filter
func MakeFilterService(broker *eventingv1.Broker) *corev1.Service {
	name := FilterName(broker.Name)
	labels := FilterLabels(broker.Name)

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       broker.Namespace,
			Labels:          labels,
			OwnerReferences: []metav1.OwnerReference{*kmeta.NewControllerRef(broker)},
		},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{
				{
					Name:       IngressPortName,
					Protocol:   corev1.ProtocolTCP,
					Port:       80,
					TargetPort: intstr.FromInt(FilterPortNumber),
				},
			},
		},
	}
}

// IsControllerNATSEnv reports whether the controller owns this filter setting.
func IsControllerNATSEnv(name string) bool {
	return name == "NATS_CONFIG" || name == "NATS_URL" || name == system.NamespaceEnvKey
}

func makeFilterEnv(args *FilterArgs) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{
			Name:  system.NamespaceEnvKey,
			Value: system.Namespace(),
		},
		{
			Name:  "BROKER_NAME",
			Value: args.Broker.Name,
		},
		{
			Name:  "BROKER_NAMESPACE",
			Value: args.Broker.Namespace,
		},
		{
			Name:  "STREAM_NAME",
			Value: args.StreamName,
		},
		{
			// Escape literal dollars in both settings before kubelet expands environment references.
			Name:  "NATS_URL",
			Value: strings.ReplaceAll(args.NatsURL, "$", "$$"),
		},
		{
			// NATS_CONFIG is the controller's startup snapshot of the full
			// non-secret connection configuration. NATS_URL remains for rolling
			// downgrade compatibility; new filters give NATS_CONFIG precedence.
			Name:  "NATS_CONFIG",
			Value: strings.ReplaceAll(args.NatsConfigJSON, "$", "$$"),
		},
		{
			Name:  "METRICS_DOMAIN",
			Value: "knative.dev/eventing",
		},
		{
			Name:  "CONFIG_LOGGING_NAME",
			Value: "config-logging",
		},
		{
			Name:  "CONFIG_LEADERELECTION_NAME",
			Value: "config-leader-election",
		},
		{
			Name: "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.name",
				},
			},
		},
		{
			Name:  "CONTAINER_NAME",
			Value: FilterContainerName,
		},
	}

	if args.Template != nil {
		for _, variable := range args.Template.Env {
			if IsControllerNATSEnv(variable.Name) {
				continue
			}
			env = append(env, variable)
		}
	}

	return env
}

// httpProbe returns an HTTP GET probe on the filter port. The timeout and
// thresholds are the API server defaults, set explicitly because DeepDerivative
// does not treat a zero number as unset.
func httpProbe(path string) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path: path,
				Port: intstr.FromInt(FilterPortNumber),
			},
		},
		InitialDelaySeconds: 5,
		PeriodSeconds:       10,
		TimeoutSeconds:      1,
		SuccessThreshold:    1,
		FailureThreshold:    3,
	}
}
