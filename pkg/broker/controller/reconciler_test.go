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
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/nats-io/nats.go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	appsv1listers "k8s.io/client-go/listers/apps/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	"go.uber.org/zap"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/logging"

	eventingv1 "knative.dev/eventing/pkg/apis/eventing/v1"
	eventinglisters "knative.dev/eventing/pkg/client/listers/eventing/v1"

	eventingv1alpha1 "knative.dev/eventing-natss/pkg/apis/eventing/v1alpha1"
	messagingv1alpha1 "knative.dev/eventing-natss/pkg/apis/messaging/v1alpha1"
	brokerconfig "knative.dev/eventing-natss/pkg/broker/config"
	"knative.dev/eventing-natss/pkg/broker/contract"
	"knative.dev/eventing-natss/pkg/broker/controller/resources"
	brokerutils "knative.dev/eventing-natss/pkg/broker/utils"
	natsTesting "knative.dev/eventing-natss/pkg/channel/jetstream/dispatcher/testing"
)

const (
	testNamespace  = "test-ns"
	testBrokerName = "test-broker"
)

func testBroker(ns, name string) *eventingv1.Broker {
	return &eventingv1.Broker{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
}

func testTrigger(ns, name, brokerName string) *eventingv1.Trigger {
	return &eventingv1.Trigger{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       eventingv1.TriggerSpec{Broker: brokerName},
	}
}

func TestHasTriggers(t *testing.T) {
	tests := []struct {
		name     string
		triggers []*eventingv1.Trigger
		want     bool
	}{
		{name: "no triggers", want: false},
		{
			name:     "matching trigger",
			triggers: []*eventingv1.Trigger{testTrigger(testNamespace, "t1", testBrokerName)},
			want:     true,
		},
		{
			name:     "only trigger for another broker",
			triggers: []*eventingv1.Trigger{testTrigger(testNamespace, "t1", "other-broker")},
			want:     false,
		},
		{
			name:     "matching trigger in another namespace is ignored",
			triggers: []*eventingv1.Trigger{testTrigger("other-ns", "t1", testBrokerName)},
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lister := newFakeTriggerLister()
			for _, tr := range tc.triggers {
				lister.add(tr)
			}
			r := &Reconciler{triggerLister: lister}

			got, err := r.hasTriggers(testBroker(testNamespace, testBrokerName))
			if err != nil {
				t.Fatalf("hasTriggers() error: %v", err)
			}
			if got != tc.want {
				t.Errorf("hasTriggers() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeleteFilter(t *testing.T) {
	name := resources.FilterName(testBrokerName)

	t.Run("deletes existing filter deployment and service", func(t *testing.T) {
		kube := kubefake.NewSimpleClientset(
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name}},
		)
		r := &Reconciler{kubeClientSet: kube}
		ctx := logging.WithLogger(context.Background(), zap.NewNop().Sugar())

		if err := r.deleteFilter(ctx, testBroker(testNamespace, testBrokerName)); err != nil {
			t.Fatalf("deleteFilter() error: %v", err)
		}

		if _, err := kube.AppsV1().Deployments(testNamespace).Get(ctx, name, metav1.GetOptions{}); !apierrs.IsNotFound(err) {
			t.Errorf("deployment: expected NotFound, got %v", err)
		}
		if _, err := kube.CoreV1().Services(testNamespace).Get(ctx, name, metav1.GetOptions{}); !apierrs.IsNotFound(err) {
			t.Errorf("service: expected NotFound, got %v", err)
		}
	})

	t.Run("no error when filter is already absent", func(t *testing.T) {
		r := &Reconciler{kubeClientSet: kubefake.NewSimpleClientset()}
		ctx := logging.WithLogger(context.Background(), zap.NewNop().Sugar())

		if err := r.deleteFilter(ctx, testBroker(testNamespace, testBrokerName)); err != nil {
			t.Errorf("deleteFilter() on absent filter returned error: %v", err)
		}
	})

	t.Run("surfaces a non-NotFound delete error and marks filter failed", func(t *testing.T) {
		kube := kubefake.NewSimpleClientset()
		kube.PrependReactor("delete", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("boom")
		})
		r := &Reconciler{kubeClientSet: kube}
		ctx := logging.WithLogger(context.Background(), zap.NewNop().Sugar())

		b := testBroker(testNamespace, testBrokerName)
		if err := r.deleteFilter(ctx, b); err == nil {
			t.Fatal("deleteFilter() expected an error, got nil")
		}
		if cond := b.Status.GetCondition(eventingv1.BrokerConditionFilter); cond == nil || cond.IsTrue() {
			t.Errorf("expected BrokerConditionFilter to be marked failed, got %v", cond)
		}
	})
}

func testContext() context.Context {
	ctx := logging.WithLogger(context.Background(), zap.NewNop().Sugar())
	return controller.WithEventRecorder(ctx, record.NewFakeRecorder(100))
}

func newDeploymentLister(objs ...*appsv1.Deployment) appsv1listers.DeploymentLister {
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, o := range objs {
		_ = idx.Add(o)
	}
	return appsv1listers.NewDeploymentLister(idx)
}

func newServiceLister(objs ...*corev1.Service) corev1listers.ServiceLister {
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, o := range objs {
		_ = idx.Add(o)
	}
	return corev1listers.NewServiceLister(idx)
}

func deploymentWithReady(ns, name string, ready int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Status:     appsv1.DeploymentStatus{ReadyReplicas: ready},
	}
}

func TestReconcileDataplaneRBAC(t *testing.T) {
	kube := kubefake.NewSimpleClientset()
	r := &Reconciler{kubeClientSet: kube, filterServiceAccount: "dp-sa"}
	ctx := testContext()
	b := testBroker(testNamespace, testBrokerName)

	if err := r.reconcileDataplaneRBAC(ctx, b); err != nil {
		t.Fatalf("reconcileDataplaneRBAC() error: %v", err)
	}
	if _, err := kube.CoreV1().ServiceAccounts(testNamespace).Get(ctx, "dp-sa", metav1.GetOptions{}); err != nil {
		t.Errorf("service account not created: %v", err)
	}
	crbName := DataplaneClusterRoleName + "-" + testNamespace
	if _, err := kube.RbacV1().ClusterRoleBindings().Get(ctx, crbName, metav1.GetOptions{}); err != nil {
		t.Errorf("cluster role binding not created: %v", err)
	}
	// Running again is a no-op (resources already exist).
	if err := r.reconcileDataplaneRBAC(ctx, b); err != nil {
		t.Errorf("second reconcileDataplaneRBAC() error: %v", err)
	}
}

func TestReconcileStream(t *testing.T) {
	s := natsTesting.RunBasicJetstreamServer()
	defer natsTesting.ShutdownJSServerAndRemoveStorage(t, s)
	conn, js := natsTesting.JsClient(t, s)
	defer conn.Close()

	r := &Reconciler{js: js}
	recorder := record.NewFakeRecorder(10)
	ctx := controller.WithEventRecorder(testContext(), recorder)
	b := testBroker(testNamespace, testBrokerName)
	streamName := brokerutils.BrokerStreamName(b)
	publish := brokerutils.BrokerPublishSubjectName(b.Namespace, b.Name)

	if err := r.reconcileStream(ctx, b, streamName, publish, brokerconfig.DefaultBrokerConfig()); err != nil {
		t.Fatalf("reconcileStream() error: %v", err)
	}
	if diff := cmp.Diff([]string{"Normal " + ReasonStreamCreated + " JetStream stream created"}, drainEvents(recorder)); diff != "" {
		t.Fatalf("events after create (-want +got):\n%s", diff)
	}
	if _, err := js.Publish(publish+".event", []byte("stored-before-update")); err != nil {
		t.Fatalf("Publish() before stream update: %v", err)
	}

	// An unchanged configuration leaves the stream as it is.
	if err := r.reconcileStream(ctx, b, streamName, publish, brokerconfig.DefaultBrokerConfig()); err != nil {
		t.Fatalf("reconcileStream() with unchanged config error: %v", err)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Errorf("unchanged config recorded events %q, want none", events)
	}

	// A changed configuration is applied to the existing stream in place,
	// without deleting the messages it stores.
	updatedConfig := brokerconfig.DefaultBrokerConfig()
	updatedConfig.Stream.MaxBytes = 123456
	if err := r.reconcileStream(ctx, b, streamName, publish, updatedConfig); err != nil {
		t.Fatalf("reconcileStream() with updated config error: %v", err)
	}
	if diff := cmp.Diff([]string{"Normal " + ReasonStreamUpdated + " JetStream stream updated"}, drainEvents(recorder)); diff != "" {
		t.Errorf("events after update (-want +got):\n%s", diff)
	}
	info, err := js.StreamInfo(streamName)
	if err != nil {
		t.Fatalf("StreamInfo() after update: %v", err)
	}
	if info.Config.MaxBytes != updatedConfig.Stream.MaxBytes {
		t.Errorf("stream MaxBytes = %d, want %d", info.Config.MaxBytes, updatedConfig.Stream.MaxBytes)
	}
	if info.State.Msgs != 1 {
		t.Errorf("stream messages after update = %d, want 1", info.State.Msgs)
	}

	// JetStream cannot change the storage type of a stream. The rejection is
	// reported on the Broker instead of being ignored.
	rejectedConfig := brokerconfig.DefaultBrokerConfig()
	rejectedConfig.Stream.Storage = messagingv1alpha1.MemoryStorage
	if err := r.reconcileStream(ctx, b, streamName, publish, rejectedConfig); err == nil {
		t.Fatal("reconcileStream() with a storage change returned nil, want error")
	}
	if cond := b.Status.GetCondition(eventingv1.BrokerConditionIngress); cond == nil || cond.Reason != "StreamUpdateFailed" {
		t.Errorf("ingress condition after rejected update = %v, want reason StreamUpdateFailed", cond)
	}
}

func TestPropagateIngressAvailability(t *testing.T) {
	const ingressNS, ingressName = "knative-eventing", "nats-broker-ingress"
	tests := []struct {
		name      string
		dep       *appsv1.Deployment
		wantReady bool
	}{
		{name: "ready", dep: deploymentWithReady(ingressNS, ingressName, 1), wantReady: true},
		{name: "no ready replicas", dep: deploymentWithReady(ingressNS, ingressName, 0), wantReady: false},
		{name: "missing", dep: nil, wantReady: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var deps []*appsv1.Deployment
			if tc.dep != nil {
				deps = append(deps, tc.dep)
			}
			r := &Reconciler{deploymentLister: newDeploymentLister(deps...), ingressServiceName: ingressName, ingressNamespace: ingressNS}
			b := testBroker(testNamespace, testBrokerName)
			if err := r.propagateIngressAvailability(testContext(), b); err != nil {
				t.Fatalf("propagateIngressAvailability() error: %v", err)
			}
			cond := b.Status.GetCondition(eventingv1.BrokerConditionIngress)
			if tc.wantReady != (cond != nil && cond.IsTrue()) {
				t.Errorf("ingress condition = %v, wantReady %v", cond, tc.wantReady)
			}
		})
	}
}

func TestPropagateFilterAvailability(t *testing.T) {
	filterName := resources.FilterName(testBrokerName)
	tests := []struct {
		name      string
		dep       *appsv1.Deployment
		wantReady bool
	}{
		{name: "ready", dep: deploymentWithReady(testNamespace, filterName, 1), wantReady: true},
		{name: "no ready replicas", dep: deploymentWithReady(testNamespace, filterName, 0), wantReady: false},
		{name: "missing", dep: nil, wantReady: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var deps []*appsv1.Deployment
			if tc.dep != nil {
				deps = append(deps, tc.dep)
			}
			r := &Reconciler{deploymentLister: newDeploymentLister(deps...)}
			b := testBroker(testNamespace, testBrokerName)
			if err := r.propagateFilterAvailability(testContext(), b, nil); err != nil {
				t.Fatalf("propagateFilterAvailability() error: %v", err)
			}
			cond := b.Status.GetCondition(eventingv1.BrokerConditionFilter)
			if tc.wantReady != (cond != nil && cond.IsTrue()) {
				t.Errorf("filter condition = %v, wantReady %v", cond, tc.wantReady)
			}
		})
	}
}

func TestReconcileFilterServiceCreate(t *testing.T) {
	kube := kubefake.NewSimpleClientset()
	r := &Reconciler{kubeClientSet: kube, serviceLister: newServiceLister()}
	b := testBroker(testNamespace, testBrokerName)

	svc, err := r.reconcileFilterService(testContext(), b)
	if err != nil {
		t.Fatalf("reconcileFilterService() error: %v", err)
	}
	if svc == nil {
		t.Fatal("reconcileFilterService() returned nil service")
	}
	if _, gerr := kube.CoreV1().Services(testNamespace).Get(context.Background(), resources.FilterName(testBrokerName), metav1.GetOptions{}); gerr != nil {
		t.Errorf("filter service not created: %v", gerr)
	}
}

func TestOversizedNATSConfigMarksFilterFailedBeforeDeployment(t *testing.T) {
	r := &Reconciler{natsConfigJSON: strings.Repeat("x", 128*1024)}
	b := testBroker(testNamespace, testBrokerName)
	err := r.reconcileFilterDeployment(testContext(), b, "TEST_STREAM", brokerconfig.DefaultBrokerConfig())
	if !controller.IsPermanentError(err) {
		t.Fatalf("expected a permanent configuration error, got %v", err)
	}
	cond := b.Status.GetCondition(eventingv1.BrokerConditionFilter)
	if cond == nil || !cond.IsFalse() || cond.Reason != "NATSConfigTooLarge" || !strings.Contains(cond.Message, "tls.secret") {
		t.Errorf("expected filter failure with a Secret reference suggestion, got %v", cond)
	}
}

func TestReconcileFilterDeploymentCreate(t *testing.T) {
	kube := kubefake.NewSimpleClientset()
	r := &Reconciler{
		kubeClientSet:        kube,
		deploymentLister:     newDeploymentLister(),
		filterImage:          "filter:latest",
		filterServiceAccount: "dp-sa",
		natsURL:              "nats://localhost:4222",
	}
	b := testBroker(testNamespace, testBrokerName)

	recorder := record.NewFakeRecorder(10)
	ctx := controller.WithEventRecorder(testContext(), recorder)
	cfg := brokerconfig.DefaultBrokerConfig()
	cfg.Filter = &eventingv1alpha1.DeploymentTemplate{Env: []corev1.EnvVar{{Name: "NATS_URL", Value: "nats://ignored"}}}
	if err := r.reconcileFilterDeployment(ctx, b, "TEST_STREAM", cfg); err != nil {
		t.Fatalf("reconcileFilterDeployment() error: %v", err)
	}
	events := strings.Join(drainEvents(recorder), "\n")
	if !strings.Contains(events, "Warning "+ReasonFilterEnvIgnored) || !strings.Contains(events, "NATS_URL") || strings.Contains(events, "nats://ignored") {
		t.Errorf("expected a warning naming only the ignored variable, got %s", events)
	}
	created, err := kube.AppsV1().Deployments(testNamespace).Get(ctx, resources.FilterName(testBrokerName), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("filter deployment not created: %v", err)
	}
	r.deploymentLister = newDeploymentLister(created)
	if err := r.reconcileFilterDeployment(ctx, b, "TEST_STREAM", cfg); err != nil {
		t.Fatal(err)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Errorf("unexpected events on unchanged template: %v", events)
	}
	cfg.Filter.Env[0].Name = "NATS_CONFIG"
	if err := r.reconcileFilterDeployment(ctx, b, "TEST_STREAM", cfg); err != nil {
		t.Fatal(err)
	}
	if events := strings.Join(drainEvents(recorder), "\n"); !strings.Contains(events, "NATS_CONFIG") {
		t.Errorf("missing warning on changed conflict: %s", events)
	}
}

func TestReconcileFilterServiceUpdate(t *testing.T) {
	name := resources.FilterName(testBrokerName)
	// Existing service with an empty spec differs from the expected spec, so the
	// update branch runs.
	existing := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name}}
	kube := kubefake.NewSimpleClientset(existing)
	r := &Reconciler{kubeClientSet: kube, serviceLister: newServiceLister(existing)}

	if _, err := r.reconcileFilterService(testContext(), testBroker(testNamespace, testBrokerName)); err != nil {
		t.Fatalf("reconcileFilterService() error: %v", err)
	}
	got, err := kube.CoreV1().Services(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get service: %v", err)
	}
	if len(got.Spec.Ports) == 0 {
		t.Error("service spec was not updated to the expected spec")
	}
}

func TestReconcileFilterDeploymentUpdate(t *testing.T) {
	name := resources.FilterName(testBrokerName)
	existing := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name}}
	kube := kubefake.NewSimpleClientset(existing)
	r := &Reconciler{
		kubeClientSet:        kube,
		deploymentLister:     newDeploymentLister(existing),
		filterImage:          "filter:latest",
		filterServiceAccount: "dp-sa",
		natsURL:              "nats://localhost:4222",
		natsConfigJSON:       `{"url":"tls://nats.example:4222"}`,
	}

	if err := r.reconcileFilterDeployment(testContext(), testBroker(testNamespace, testBrokerName), "TEST_STREAM", brokerconfig.DefaultBrokerConfig()); err != nil {
		t.Fatalf("reconcileFilterDeployment() error: %v", err)
	}
	got, err := kube.AppsV1().Deployments(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if len(got.Spec.Template.Spec.Containers) == 0 {
		t.Error("deployment spec was not updated to the expected spec")
	}
	envValues := make(map[string]string)
	for _, env := range got.Spec.Template.Spec.Containers[0].Env {
		envValues[env.Name] = env.Value
	}
	if got, want := envValues["NATS_CONFIG"], r.natsConfigJSON; got != want {
		t.Errorf("NATS_CONFIG = %q, want controller snapshot %q", got, want)
	}
}

func TestReconcileFilterDeploymentMetadata(t *testing.T) {
	for _, mode := range []string{"tracked deployment", "existing deployment without metadata tracking"} {
		t.Run(mode, func(t *testing.T) {
			kube := kubefake.NewSimpleClientset()
			r := &Reconciler{
				kubeClientSet:        kube,
				deploymentLister:     newDeploymentLister(),
				filterImage:          "filter:latest",
				filterServiceAccount: "dp-sa",
				natsURL:              "nats://localhost:4222",
			}
			b := testBroker(testNamespace, testBrokerName)
			cfg := brokerconfig.DefaultBrokerConfig()
			cfg.Filter = &eventingv1alpha1.DeploymentTemplate{
				Labels:      map[string]string{"team": "initial", "removed": "label"},
				Annotations: map[string]string{"note": "initial", "removed": "annotation"},
			}
			if err := r.reconcileFilterDeployment(testContext(), b, "TEST_STREAM", cfg); err != nil {
				t.Fatal(err)
			}
			deployments := kube.AppsV1().Deployments(testNamespace)
			name := resources.FilterName(testBrokerName)
			existing, err := deployments.Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "existing deployment without metadata tracking" {
				delete(existing.Annotations, filterMetadataAnnotation)
			}
			existing.Labels["external"] = "keep"
			existing.Annotations["external"] = "keep"
			existing.Annotations["deployment.kubernetes.io/revision"] = "7"
			existing, err = deployments.Update(context.Background(), existing, metav1.UpdateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			// Adopt the current keys before exercising their removal, including on
			// Deployments created by a controller that did not record those keys.
			r.deploymentLister = newDeploymentLister(existing)
			if err := r.reconcileFilterDeployment(testContext(), b, "TEST_STREAM", cfg); err != nil {
				t.Fatal(err)
			}

			steps := []struct {
				name        string
				template    *eventingv1alpha1.DeploymentTemplate
				wantLabels  map[string]string
				wantNotes   map[string]string
				wantUpdates int
			}{
				{
					name: "change only deployment labels and annotations",
					template: &eventingv1alpha1.DeploymentTemplate{
						Labels: map[string]string{
							"team": "updated", "added": "label", "removed": "label",
							resources.BrokerLabelKey: "wrong", resources.RoleLabelKey: "wrong",
						},
						Annotations: map[string]string{"note": "updated", "added": "annotation", "removed": "annotation"},
					},
					wantLabels:  map[string]string{"team": "updated", "added": "label", "removed": "label"},
					wantNotes:   map[string]string{"note": "updated", "added": "annotation", "removed": "annotation"},
					wantUpdates: 1,
				},
				{
					name: "remove configured metadata keys",
					template: &eventingv1alpha1.DeploymentTemplate{
						Labels:      map[string]string{"team": "updated", "added": "label"},
						Annotations: map[string]string{"note": "updated", "added": "annotation"},
					},
					wantLabels:  map[string]string{"team": "updated", "added": "label"},
					wantNotes:   map[string]string{"note": "updated", "added": "annotation"},
					wantUpdates: 1,
				},
				{name: "remove filter template", wantUpdates: 1},
				{name: "unchanged metadata does not cause an update"},
			}
			for _, step := range steps {
				t.Run(step.name, func(t *testing.T) {
					existing, err := deployments.Get(context.Background(), name, metav1.GetOptions{})
					if err != nil {
						t.Fatal(err)
					}
					before := existing.DeepCopy()
					r.deploymentLister = newDeploymentLister(existing)
					cfg.Filter = step.template
					kube.ClearActions()
					if err := r.reconcileFilterDeployment(testContext(), b, "TEST_STREAM", cfg); err != nil {
						t.Fatal(err)
					}
					updates := 0
					for _, action := range kube.Actions() {
						if action.Matches("update", "deployments") {
							updates++
						}
					}
					if updates != step.wantUpdates {
						t.Errorf("deployment updates = %d, want %d", updates, step.wantUpdates)
					}
					got, err := deployments.Get(context.Background(), name, metav1.GetOptions{})
					if err != nil {
						t.Fatal(err)
					}
					wantLabels := resources.FilterLabels(b.Name)
					wantLabels["external"] = "keep"
					maps.Copy(wantLabels, step.wantLabels)
					if diff := cmp.Diff(wantLabels, got.Labels); diff != "" {
						t.Errorf("labels (-want +got):\n%s", diff)
					}
					wantNotes := map[string]string{"external": "keep", "deployment.kubernetes.io/revision": "7"}
					maps.Copy(wantNotes, step.wantNotes)
					annotations := got.DeepCopy().Annotations
					delete(annotations, filterMetadataAnnotation)
					if diff := cmp.Diff(wantNotes, annotations); diff != "" {
						t.Errorf("annotations (-want +got):\n%s", diff)
					}
					if diff := cmp.Diff(before.Spec, got.Spec); diff != "" {
						t.Errorf("metadata-only update changed deployment spec (-before +after):\n%s", diff)
					}
					if diff := cmp.Diff(before, existing); diff != "" {
						t.Errorf("modified informer cache (-before +after):\n%s", diff)
					}
				})
			}
		})
	}
}

func TestEnqueueBrokerOfTrigger(t *testing.T) {
	var got []types.NamespacedName
	h := enqueueBrokerOfTrigger(func(k types.NamespacedName) { got = append(got, k) })

	h(testTrigger(testNamespace, "t1", "broker-a"))                                                // enqueues broker-a
	h(&corev1.Pod{})                                                                               // not a trigger → ignored
	h(cache.DeletedFinalStateUnknown{Key: "k", Obj: testTrigger(testNamespace, "t2", "broker-b")}) // tombstone → broker-b
	h(testTrigger(testNamespace, "t3", ""))                                                        // empty broker ref → ignored

	want := []types.NamespacedName{
		{Namespace: testNamespace, Name: "broker-a"},
		{Namespace: testNamespace, Name: "broker-b"},
	}
	if len(got) != len(want) {
		t.Fatalf("enqueued %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("enqueued[%d] = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestFinalizeKind(t *testing.T) {
	t.Setenv("SYSTEM_NAMESPACE", "knative-eventing")

	s := natsTesting.RunBasicJetstreamServer()
	defer natsTesting.ShutdownJSServerAndRemoveStorage(t, s)
	conn, js := natsTesting.JsClient(t, s)
	defer conn.Close()

	kube := kubefake.NewSimpleClientset()
	cmLister := corev1listers.NewConfigMapLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}))
	r := &Reconciler{js: js, contractManager: contract.NewManager(kube, cmLister)}
	ctx := testContext()
	b := testBroker(testNamespace, testBrokerName)

	streamName := brokerutils.BrokerStreamName(b)
	if _, err := js.AddStream(&nats.StreamConfig{
		Name:     streamName,
		Subjects: []string{brokerutils.BrokerPublishSubjectName(b.Namespace, b.Name) + ".>"},
	}); err != nil {
		t.Fatalf("AddStream() error: %v", err)
	}

	if err := r.FinalizeKind(ctx, b); err != nil {
		t.Fatalf("FinalizeKind() error: %v", err)
	}
	if _, err := js.StreamInfo(streamName); !errors.Is(err, nats.ErrStreamNotFound) {
		t.Errorf("stream not deleted: got err %v", err)
	}
}

func TestReconcileKind(t *testing.T) {
	const ingressNS, ingressName = "knative-eventing", "nats-broker-ingress"

	setup := func(t *testing.T, triggers ...*eventingv1.Trigger) (*Reconciler, *kubefake.Clientset) {
		t.Setenv("SYSTEM_NAMESPACE", ingressNS)
		s := natsTesting.RunBasicJetstreamServer()
		t.Cleanup(func() { natsTesting.ShutdownJSServerAndRemoveStorage(t, s) })
		conn, js := natsTesting.JsClient(t, s)
		t.Cleanup(func() { conn.Close() })

		kube := kubefake.NewSimpleClientset()
		cmLister := corev1listers.NewConfigMapLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}))
		triggerLister := newFakeTriggerLister()
		for _, tr := range triggers {
			triggerLister.add(tr)
		}
		r := &Reconciler{
			kubeClientSet:        kube,
			js:                   js,
			triggerLister:        triggerLister,
			deploymentLister:     newDeploymentLister(deploymentWithReady(ingressNS, ingressName, 1)),
			serviceLister:        newServiceLister(),
			contractManager:      contract.NewManager(kube, cmLister),
			filterImage:          "filter:latest",
			filterServiceAccount: "dp-sa",
			natsURL:              "nats://localhost:4222",
			ingressServiceName:   ingressName,
			ingressNamespace:     ingressNS,
		}
		return r, kube
	}

	t.Run("no triggers: no filter created, filter condition NoTriggers", func(t *testing.T) {
		r, kube := setup(t)
		b := testBroker(testNamespace, testBrokerName)

		if err := r.ReconcileKind(testContext(), b); err != nil {
			t.Fatalf("ReconcileKind() error: %v", err)
		}
		if _, err := kube.AppsV1().Deployments(testNamespace).Get(context.Background(), resources.FilterName(testBrokerName), metav1.GetOptions{}); !apierrs.IsNotFound(err) {
			t.Errorf("filter deployment should not exist, got err %v", err)
		}
		cond := b.Status.GetCondition(eventingv1.BrokerConditionFilter)
		if cond == nil || cond.Reason != "NoTriggers" {
			t.Errorf("filter condition = %v, want reason NoTriggers", cond)
		}
	})

	t.Run("with a trigger: filter deployment is created", func(t *testing.T) {
		r, kube := setup(t, testTrigger(testNamespace, "t1", testBrokerName))
		b := testBroker(testNamespace, testBrokerName)

		if err := r.ReconcileKind(testContext(), b); err != nil {
			t.Fatalf("ReconcileKind() error: %v", err)
		}
		if _, err := kube.AppsV1().Deployments(testNamespace).Get(context.Background(), resources.FilterName(testBrokerName), metav1.GetOptions{}); err != nil {
			t.Errorf("filter deployment should be created: %v", err)
		}
	})

	t.Run("legacy annotation continues reconciling the stream and filter", func(t *testing.T) {
		r, kube := setup(t, testTrigger(testNamespace, "t1", testBrokerName))
		b := testBroker(testNamespace, testBrokerName)
		b.Spec.Config = &duckv1.KReference{APIVersion: "v1", Kind: "ConfigMap", Namespace: ingressNS, Name: "config-br-default-channel"}
		b.Annotations = map[string]string{brokerconfig.LegacyConfigAnnotation: `{"stream":{"maxMsgs":123},"filter":{"replicas":2}}`}
		if err := r.ReconcileKind(testContext(), b); err != nil {
			t.Fatalf("ReconcileKind() error: %v", err)
		}
		if cond := b.Status.GetCondition(eventingv1.BrokerConditionIngress); cond == nil || !cond.IsTrue() {
			t.Errorf("ingress condition = %+v, want ready", cond)
		}
		deployment, err := kube.AppsV1().Deployments(testNamespace).Get(context.Background(), resources.FilterName(testBrokerName), metav1.GetOptions{})
		if err != nil {
			t.Fatalf("filter deployment should be created: %v", err)
		}
		if *deployment.Spec.Replicas != 2 {
			t.Errorf("filter replicas = %d, want 2", *deployment.Spec.Replicas)
		}
		stream, err := r.js.StreamInfo(brokerutils.BrokerStreamName(b))
		if err != nil {
			t.Fatalf("stream should be created: %v", err)
		}
		if stream.Config.MaxMsgs != 123 {
			t.Errorf("stream maxMsgs = %d, want 123", stream.Config.MaxMsgs)
		}
	})

	t.Run("invalid legacy annotation reports ConfigLoadFailed", func(t *testing.T) {
		r := newBrokerConfigReconciler()
		b := testBroker(testNamespace, testBrokerName)
		b.Annotations = map[string]string{brokerconfig.LegacyConfigAnnotation: `{"stream":`}
		if err := r.ReconcileKind(testContext(), b); err == nil {
			t.Fatal("ReconcileKind() succeeded, want ConfigLoadFailed")
		}
		if cond := b.Status.GetCondition(eventingv1.BrokerConditionIngress); cond == nil || cond.Reason != "ConfigLoadFailed" {
			t.Errorf("ingress condition = %+v, want ConfigLoadFailed", cond)
		}
	})
}

// fakeTriggerLister implements eventinglisters.TriggerLister for testing.
type fakeTriggerLister struct {
	triggers map[string]map[string]*eventingv1.Trigger
}

func newFakeTriggerLister() *fakeTriggerLister {
	return &fakeTriggerLister{triggers: make(map[string]map[string]*eventingv1.Trigger)}
}

func (f *fakeTriggerLister) add(tr *eventingv1.Trigger) {
	if f.triggers[tr.Namespace] == nil {
		f.triggers[tr.Namespace] = make(map[string]*eventingv1.Trigger)
	}
	f.triggers[tr.Namespace][tr.Name] = tr
}

func (f *fakeTriggerLister) List(labels.Selector) ([]*eventingv1.Trigger, error) {
	var result []*eventingv1.Trigger
	for _, ns := range f.triggers {
		for _, tr := range ns {
			result = append(result, tr)
		}
	}
	return result, nil
}

func (f *fakeTriggerLister) Triggers(namespace string) eventinglisters.TriggerNamespaceLister {
	return &fakeTriggerNamespaceLister{triggers: f.triggers[namespace]}
}

type fakeTriggerNamespaceLister struct {
	triggers map[string]*eventingv1.Trigger
}

func (f *fakeTriggerNamespaceLister) List(labels.Selector) ([]*eventingv1.Trigger, error) {
	result := make([]*eventingv1.Trigger, 0, len(f.triggers))
	for _, tr := range f.triggers {
		result = append(result, tr)
	}
	return result, nil
}

func (f *fakeTriggerNamespaceLister) Get(name string) (*eventingv1.Trigger, error) {
	if tr, ok := f.triggers[name]; ok {
		return tr, nil
	}
	return nil, apierrs.NewNotFound(schema.GroupResource{Group: "eventing.knative.dev", Resource: "triggers"}, name)
}
