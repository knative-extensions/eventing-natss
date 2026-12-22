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
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	eventingv1 "knative.dev/eventing/pkg/apis/eventing/v1"
	"knative.dev/pkg/ptr"

	eventingv1alpha1 "knative.dev/eventing-natss/pkg/apis/eventing/v1alpha1"
)

func TestMakeFilterDeployment(t *testing.T) {
	broker := &eventingv1.Broker{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-broker",
			Namespace: "test-namespace",
			UID:       "test-uid",
		},
	}

	tests := []struct {
		name          string
		args          *FilterArgs
		wantName      string
		wantNamespace string
		wantReplicas  int32
		wantImage     string
		wantLabels    map[string]string
	}{
		{
			name: "basic deployment",
			args: &FilterArgs{
				Broker:             broker,
				Image:              "gcr.io/test/filter:latest",
				ServiceAccountName: "test-sa",
				StreamName:         "TEST_STREAM",
				NatsURL:            "nats://nats:4222",
			},
			wantName:      "test-broker-broker-filter",
			wantNamespace: "test-namespace",
			wantReplicas:  1,
			wantImage:     "gcr.io/test/filter:latest",
			wantLabels: map[string]string{
				BrokerLabelKey: "test-broker",
				RoleLabelKey:   FilterRoleLabelValue,
			},
		},
		{
			name: "deployment with zero replicas",
			args: &FilterArgs{
				Broker:             broker,
				Image:              "gcr.io/test/filter:latest",
				ServiceAccountName: "test-sa",
				StreamName:         "TEST_STREAM",
				NatsURL:            "nats://nats:4222",
				Template: &eventingv1alpha1.DeploymentTemplate{
					Replicas: ptr.Int32(0),
				},
			},
			wantName:      "test-broker-broker-filter",
			wantNamespace: "test-namespace",
			wantReplicas:  0,
			wantImage:     "gcr.io/test/filter:latest",
			wantLabels: map[string]string{
				BrokerLabelKey: "test-broker",
				RoleLabelKey:   FilterRoleLabelValue,
			},
		},
		{
			name: "deployment with template",
			args: &FilterArgs{
				Broker:             broker,
				Image:              "gcr.io/test/filter:latest",
				ServiceAccountName: "test-sa",
				StreamName:         "TEST_STREAM",
				NatsURL:            "nats://nats:4222",
				Template: &eventingv1alpha1.DeploymentTemplate{
					Replicas: ptr.Int32(5),
					Labels: map[string]string{
						"custom": "label",
					},
					Annotations: map[string]string{
						"custom": "annotation",
					},
				},
			},
			wantName:      "test-broker-broker-filter",
			wantNamespace: "test-namespace",
			wantReplicas:  5,
			wantImage:     "gcr.io/test/filter:latest",
			wantLabels: map[string]string{
				BrokerLabelKey: "test-broker",
				RoleLabelKey:   FilterRoleLabelValue,
				"custom":       "label",
			},
		},
		{
			name: "deployment with pod labels and annotations",
			args: &FilterArgs{
				Broker:             broker,
				Image:              "gcr.io/test/filter:latest",
				ServiceAccountName: "test-sa",
				StreamName:         "TEST_STREAM",
				NatsURL:            "nats://nats:4222",
				Template: &eventingv1alpha1.DeploymentTemplate{
					PodLabels: map[string]string{
						"pod-label": "value",
					},
					PodAnnotations: map[string]string{
						"pod-annotation": "value",
					},
				},
			},
			wantName:      "test-broker-broker-filter",
			wantNamespace: "test-namespace",
			wantReplicas:  1,
			wantImage:     "gcr.io/test/filter:latest",
			wantLabels: map[string]string{
				BrokerLabelKey: "test-broker",
				RoleLabelKey:   FilterRoleLabelValue,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deployment := MakeFilterDeployment(tt.args)

			if deployment.Name != tt.wantName {
				t.Errorf("Name = %v, want %v", deployment.Name, tt.wantName)
			}

			if deployment.Namespace != tt.wantNamespace {
				t.Errorf("Namespace = %v, want %v", deployment.Namespace, tt.wantNamespace)
			}

			if *deployment.Spec.Replicas != tt.wantReplicas {
				t.Errorf("Replicas = %v, want %v", *deployment.Spec.Replicas, tt.wantReplicas)
			}

			if len(deployment.Spec.Template.Spec.Containers) != 1 {
				t.Fatalf("Expected 1 container, got %d", len(deployment.Spec.Template.Spec.Containers))
			}

			container := deployment.Spec.Template.Spec.Containers[0]
			if container.Image != tt.wantImage {
				t.Errorf("Image = %v, want %v", container.Image, tt.wantImage)
			}

			if container.Name != FilterContainerName {
				t.Errorf("Container name = %v, want %v", container.Name, FilterContainerName)
			}

			// Check labels
			for k, v := range tt.wantLabels {
				if deployment.Labels[k] != v {
					t.Errorf("Label %s = %v, want %v", k, deployment.Labels[k], v)
				}
			}

			// Verify owner reference is set
			if len(deployment.OwnerReferences) != 1 {
				t.Errorf("Expected 1 owner reference, got %d", len(deployment.OwnerReferences))
			}

			// Verify ports
			if len(container.Ports) != 2 {
				t.Errorf("Expected 2 ports, got %d", len(container.Ports))
			}

			// Verify probes are set
			if container.LivenessProbe == nil {
				t.Error("LivenessProbe should not be nil")
			}
			if container.ReadinessProbe == nil {
				t.Error("ReadinessProbe should not be nil")
			}
		})
	}
}

func TestMakeFilterDeploymentPreservesSelectorLabels(t *testing.T) {
	broker := &eventingv1.Broker{ObjectMeta: metav1.ObjectMeta{Name: "test-broker", Namespace: "test-namespace"}}
	template := &eventingv1alpha1.DeploymentTemplate{
		Labels: map[string]string{
			BrokerLabelKey: "another-broker",
			RoleLabelKey:   "custom",
			"deployment":   "custom",
		},
		PodLabels: map[string]string{
			BrokerLabelKey: "another-broker",
			RoleLabelKey:   "custom",
			"pod":          "custom",
		},
	}
	before := template.DeepCopy()
	deployment := MakeFilterDeployment(&FilterArgs{Broker: broker, Template: template})
	service := MakeFilterService(broker)
	if !labels.SelectorFromSet(deployment.Spec.Selector.MatchLabels).Matches(labels.Set(deployment.Spec.Template.Labels)) {
		t.Errorf("Deployment selector %v does not match Pod labels %v", deployment.Spec.Selector.MatchLabels, deployment.Spec.Template.Labels)
	}
	if !labels.SelectorFromSet(service.Spec.Selector).Matches(labels.Set(deployment.Spec.Template.Labels)) {
		t.Errorf("Service selector %v does not match Pod labels %v", service.Spec.Selector, deployment.Spec.Template.Labels)
	}
	for key, value := range FilterLabels(broker.Name) {
		if deployment.Labels[key] != value || deployment.Spec.Template.Labels[key] != value {
			t.Errorf("required label %q = %q not preserved on Deployment and Pod", key, value)
		}
	}
	if deployment.Labels["deployment"] != "custom" || deployment.Spec.Template.Labels["pod"] != "custom" {
		t.Error("custom labels were not preserved")
	}
	if diff := cmp.Diff(before, template); diff != "" {
		t.Errorf("input template changed (-want +got):\n%s", diff)
	}
}

func TestMakeFilterDeploymentTerminationGracePeriod(t *testing.T) {
	broker := &eventingv1.Broker{ObjectMeta: metav1.ObjectMeta{
		Name:      "test-broker",
		Namespace: "test-namespace",
		UID:       "test-uid",
	}}

	deployment := MakeFilterDeployment(&FilterArgs{Broker: broker})
	got := deployment.Spec.Template.Spec.TerminationGracePeriodSeconds
	if got == nil {
		t.Fatal("terminationGracePeriodSeconds is nil, want 45")
	}
	if *got != 45 {
		t.Errorf("terminationGracePeriodSeconds = %d, want 45", *got)
	}
}

func TestMakeFilterDeploymentWithResources(t *testing.T) {
	broker := &eventingv1.Broker{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-broker",
			Namespace: "test-namespace",
			UID:       "test-uid",
		},
	}

	args := &FilterArgs{
		Broker:             broker,
		Image:              "gcr.io/test/filter:latest",
		ServiceAccountName: "test-sa",
		StreamName:         "TEST_STREAM",
		NatsURL:            "nats://nats:4222",
		Template: &eventingv1alpha1.DeploymentTemplate{
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			},
		},
	}

	deployment := MakeFilterDeployment(args)
	container := deployment.Spec.Template.Spec.Containers[0]

	if container.Resources.Requests.Cpu().String() != "200m" {
		t.Errorf("CPU request = %v, want 200m", container.Resources.Requests.Cpu().String())
	}

	if container.Resources.Requests.Memory().String() != "256Mi" {
		t.Errorf("Memory request = %v, want 256Mi", container.Resources.Requests.Memory().String())
	}

	if container.Resources.Limits.Cpu().String() != "1" {
		t.Errorf("CPU limit = %v, want 1", container.Resources.Limits.Cpu().String())
	}
}

func TestMakeFilterDeploymentWithNodeSelector(t *testing.T) {
	broker := &eventingv1.Broker{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-broker",
			Namespace: "test-namespace",
			UID:       "test-uid",
		},
	}

	args := &FilterArgs{
		Broker:             broker,
		Image:              "gcr.io/test/filter:latest",
		ServiceAccountName: "test-sa",
		StreamName:         "TEST_STREAM",
		NatsURL:            "nats://nats:4222",
		Template: &eventingv1alpha1.DeploymentTemplate{
			NodeSelector: map[string]string{
				"disktype": "ssd",
			},
		},
	}

	deployment := MakeFilterDeployment(args)

	if deployment.Spec.Template.Spec.NodeSelector["disktype"] != "ssd" {
		t.Errorf("NodeSelector disktype = %v, want ssd", deployment.Spec.Template.Spec.NodeSelector["disktype"])
	}
}

func TestMakeFilterDeploymentWithTopologySpreadConstraints(t *testing.T) {
	broker := &eventingv1.Broker{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example-broker",
			Namespace: "example-namespace",
			UID:       "example-uid",
		},
	}

	want := []corev1.TopologySpreadConstraint{
		{
			MaxSkew:           1,
			MinDomains:        ptr.Int32(2),
			TopologyKey:       corev1.LabelHostname,
			WhenUnsatisfiable: corev1.DoNotSchedule,
			LabelSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					BrokerLabelKey: "example-broker",
					RoleLabelKey:   FilterRoleLabelValue,
				},
			},
			MatchLabelKeys: []string{"pod-template-hash"},
		},
	}

	deployment := MakeFilterDeployment(&FilterArgs{
		Broker:             broker,
		Image:              "registry.example.com/filter:latest",
		ServiceAccountName: "example-service-account",
		StreamName:         "EXAMPLE_STREAM",
		NatsURL:            "nats://nats.example-namespace.svc.cluster.local:4222",
		Template: &eventingv1alpha1.DeploymentTemplate{
			TopologySpreadConstraints: want,
		},
	})

	if diff := cmp.Diff(want, deployment.Spec.Template.Spec.TopologySpreadConstraints); diff != "" {
		t.Errorf("TopologySpreadConstraints mismatch (-want +got):\n%s", diff)
	}
}

func TestMakeFilterService(t *testing.T) {
	broker := &eventingv1.Broker{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-broker",
			Namespace: "test-namespace",
			UID:       "test-uid",
		},
	}

	service := MakeFilterService(broker)

	if service.Name != "test-broker-broker-filter" {
		t.Errorf("Name = %v, want test-broker-broker-filter", service.Name)
	}

	if service.Namespace != "test-namespace" {
		t.Errorf("Namespace = %v, want test-namespace", service.Namespace)
	}

	// Check labels
	if service.Labels[BrokerLabelKey] != "test-broker" {
		t.Errorf("Label %s = %v, want test-broker", BrokerLabelKey, service.Labels[BrokerLabelKey])
	}

	if service.Labels[RoleLabelKey] != FilterRoleLabelValue {
		t.Errorf("Label %s = %v, want %s", RoleLabelKey, service.Labels[RoleLabelKey], FilterRoleLabelValue)
	}

	// Check selector
	if service.Spec.Selector[BrokerLabelKey] != "test-broker" {
		t.Errorf("Selector %s = %v, want test-broker", BrokerLabelKey, service.Spec.Selector[BrokerLabelKey])
	}

	// Check ports
	if len(service.Spec.Ports) != 1 {
		t.Fatalf("Expected 1 port, got %d", len(service.Spec.Ports))
	}

	port := service.Spec.Ports[0]
	if port.Port != 80 {
		t.Errorf("Port = %v, want 80", port.Port)
	}

	if port.TargetPort.IntVal != FilterPortNumber {
		t.Errorf("TargetPort = %v, want %d", port.TargetPort.IntVal, FilterPortNumber)
	}

	// Verify owner reference is set
	if len(service.OwnerReferences) != 1 {
		t.Errorf("Expected 1 owner reference, got %d", len(service.OwnerReferences))
	}
}

func TestFilterNATSSettingsEscapeKubeletExpansion(t *testing.T) {
	env := makeFilterEnv(&FilterArgs{
		Broker:         &eventingv1.Broker{},
		NatsURL:        "nats://example/$$",
		NatsConfigJSON: `{"url":"nats://example/$(BROKER_NAME)"}`,
	})
	want := map[string]string{
		"NATS_URL":    "nats://example/$$$$",
		"NATS_CONFIG": `{"url":"nats://example/$$(BROKER_NAME)"}`,
	}
	for _, v := range env {
		if expected, found := want[v.Name]; found {
			if v.Value != expected {
				t.Errorf("%s = %q, want %q", v.Name, v.Value, expected)
			}
			delete(want, v.Name)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing NATS settings: %v", want)
	}
}

func TestMakeFilterEnvVars(t *testing.T) {
	t.Setenv("SYSTEM_NAMESPACE", "knative-eventing")
	broker := &eventingv1.Broker{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-broker",
			Namespace: "test-namespace",
		},
	}

	args := &FilterArgs{
		Broker:             broker,
		Image:              "gcr.io/test/filter:latest",
		ServiceAccountName: "test-sa",
		StreamName:         "TEST_STREAM",
		NatsURL:            "nats://nats:4222",
		NatsConfigJSON:     `{"url":"tls://nats:4222","auth":{"credentialFile":{"secret":{"name":"credentials"}}}}`,
		Template: &eventingv1alpha1.DeploymentTemplate{
			Env: []corev1.EnvVar{
				{Name: "SYSTEM_NAMESPACE", Value: "test-namespace"},
				{Name: "NATS_CONFIG", Value: ""},
				{Name: "CONSUMER_FETCH_BATCH_SIZE", Value: "50"},
				{Name: "NATS_URL", ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
				}},
			},
		},
	}

	deployment := MakeFilterDeployment(args)
	container := deployment.Spec.Template.Spec.Containers[0]
	envVars := container.Env

	envMap := make(map[string]string)
	for _, env := range envVars {
		if _, duplicate := envMap[env.Name]; duplicate {
			t.Errorf("duplicate environment variable %s", env.Name)
		}
		envMap[env.Name] = env.Value
	}
	if got := envMap["SYSTEM_NAMESPACE"]; got != "knative-eventing" {
		t.Errorf("SYSTEM_NAMESPACE = %q, want controller namespace", got)
	}
	if got := envMap["CONSUMER_FETCH_BATCH_SIZE"]; got != "50" {
		t.Errorf("CONSUMER_FETCH_BATCH_SIZE = %q, want template value", got)
	}

	// Check required environment variables
	if envMap["BROKER_NAME"] != "test-broker" {
		t.Errorf("BROKER_NAME = %v, want test-broker", envMap["BROKER_NAME"])
	}

	if envMap["BROKER_NAMESPACE"] != "test-namespace" {
		t.Errorf("BROKER_NAMESPACE = %v, want test-namespace", envMap["BROKER_NAMESPACE"])
	}

	if envMap["STREAM_NAME"] != "TEST_STREAM" {
		t.Errorf("STREAM_NAME = %v, want TEST_STREAM", envMap["STREAM_NAME"])
	}

	if envMap["NATS_URL"] != "nats://nats:4222" {
		t.Errorf("NATS_URL = %v, want nats://nats:4222", envMap["NATS_URL"])
	}

	if envMap["NATS_CONFIG"] != args.NatsConfigJSON {
		t.Errorf("NATS_CONFIG = %v, want controller snapshot", envMap["NATS_CONFIG"])
	}

	if envMap["CONTAINER_NAME"] != FilterContainerName {
		t.Errorf("CONTAINER_NAME = %v, want %s", envMap["CONTAINER_NAME"], FilterContainerName)
	}

	// Filter should have CONFIG_LEADERELECTION_NAME
	if envMap["CONFIG_LEADERELECTION_NAME"] != "config-leader-election" {
		t.Errorf("CONFIG_LEADERELECTION_NAME = %v, want config-leader-election", envMap["CONFIG_LEADERELECTION_NAME"])
	}
}
