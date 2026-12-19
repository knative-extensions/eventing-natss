/*
Copyright 2021 The Knative Authors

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
	"bytes"
	"context"
	"errors"
	"fmt"
	nethttp "net/http"
	"sync"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	cejs "github.com/cloudevents/sdk-go/protocol/nats_jetstream/v2"
	ce "github.com/cloudevents/sdk-go/v2"
	"github.com/cloudevents/sdk-go/v2/binding"
	"github.com/cloudevents/sdk-go/v2/event"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"knative.dev/eventing-natss/pkg/apis/messaging/v1alpha1"
	jsutils "knative.dev/eventing-natss/pkg/channel/jetstream/utils"
	commonce "knative.dev/eventing-natss/pkg/common/cloudevents"
	commonerr "knative.dev/eventing-natss/pkg/common/error"
	"knative.dev/eventing-natss/pkg/tracing"

	"knative.dev/eventing/pkg/auth"
	eventingchannels "knative.dev/eventing/pkg/channel"
	"knative.dev/eventing/pkg/eventingtls"
	"knative.dev/eventing/pkg/kncloudevents"
	"knative.dev/pkg/logging"
)

// Dispatcher is responsible for managing both directions of events over the NatsJetStreamChannel. It manages the
// lifecycle of the following components:
// - Stream per NatsJetStreamChannel
// - HTTP receiver which publishes to the desired Stream
// - Consumer per .spec.subscribers[] of a channel, forwarding events to the specified subscriber address.
type Dispatcher struct {
	receiver   *eventingchannels.EventReceiver
	dispatcher *kncloudevents.Dispatcher

	js nats.JetStreamContext

	publishSubjectFunc  StreamSubjectFunc
	consumerNameFunc    ConsumerNameFunc
	consumerSubjectFunc ConsumerSubjectFunc

	// hostToChannelMap represents a map[string]eventingchannels.ChannelReference
	hostToChannelMap sync.Map

	consumerUpdateLock sync.Mutex
	channelSubscribers map[types.NamespacedName]sets.Set[string]
	consumers          map[types.UID]Consumer
}

func NewDispatcher(ctx context.Context, args NatsDispatcherArgs) (*Dispatcher, error) {
	logger := logging.FromContext(ctx)

	oidcTokenProvider := auth.NewOIDCTokenProvider(ctx)
	d := &Dispatcher{
		dispatcher: kncloudevents.NewDispatcher(eventingtls.ClientConfig{}, oidcTokenProvider),

		js: args.JetStream,

		publishSubjectFunc:  args.SubjectFunc,
		consumerNameFunc:    args.ConsumerNameFunc,
		consumerSubjectFunc: args.ConsumerSubjectFunc,

		channelSubscribers: make(map[types.NamespacedName]sets.Set[string]),
		consumers:          make(map[types.UID]Consumer),
	}

	receiverFunc, err := eventingchannels.NewEventReceiver(
		d.messageReceiver,
		logger.Desugar(),
		eventingchannels.ResolveChannelFromHostHeader(d.getChannelReferenceFromHost),
	)
	if err != nil {
		logger.Error("failed to create message receiver")
		return nil, err
	}

	d.receiver = receiverFunc

	return d, nil
}

func (d *Dispatcher) Start(ctx context.Context) error {
	if d.receiver == nil {
		return fmt.Errorf("message receiver not set")
	}

	return d.receiver.Start(ctx)
}

// RegisterChannelHost registers the NatsDispatcher to accept HTTP events matching the specified HostName
func (d *Dispatcher) RegisterChannelHost(config ChannelConfig) error {
	if old, ok := d.hostToChannelMap.LoadOrStore(config.HostName, config.ChannelReference); ok {
		// map already contained a channel reference for this hostname, check they both reference the same channel,
		// we only care about the Name/Namespace pair matching, since stream name is immutable.
		if old != config.ChannelReference {
			// if something is already there, but it's not the same channel, then fail
			return fmt.Errorf(
				"duplicate hostName found. Each channel must have a unique host header. HostName:%s, channel:%s.%s, channel:%s.%s",
				config.HostName,
				old.(eventingchannels.ChannelReference).Namespace,
				old.(eventingchannels.ChannelReference).Name,
				config.Namespace,
				config.Name,
			)
		}
	}

	return nil
}

func (d *Dispatcher) ReconcileConsumers(ctx context.Context, config ChannelConfig, isLeader bool) error {
	logger := logging.FromContext(ctx).With(zap.Bool("is_leader", isLeader))
	channelNamespacedName := types.NamespacedName{
		Namespace: config.Namespace,
		Name:      config.Name,
	}

	d.consumerUpdateLock.Lock()
	defer d.consumerUpdateLock.Unlock()

	currentSubs := d.channelSubscribers[channelNamespacedName]
	// A replica may see a subscription before its durable exists, or lose
	// the creation reply. Either way it may later need to remove the durable.
	nextSubs := sets.New[string](config.SubscriptionsUIDs()...)

	var subErrs commonerr.SubscriberErrors
	for _, sub := range config.Subscriptions {
		uid := string(sub.UID)
		subCtx := logging.WithLogger(ctx, logger.With(zap.String("sub_uid", uid)))
		_, err := d.subscribe(subCtx, config, sub, isLeader)
		subErrs.AddError(uid, err)
	}

	for uid := range currentSubs.Difference(nextSubs) {
		if consumer := d.consumers[types.UID(uid)]; consumer != nil {
			delete(d.consumers, types.UID(uid))
			subErrs.AddError(uid, consumer.Close())
		}
		// ObserveDeletion has no stream name. Only local cleanup remains.
		if config.StreamName == "" {
			continue
		}
		name := d.consumerNameFunc(uid)
		var err error
		if isLeader {
			err = d.js.DeleteConsumer(config.StreamName, name)
		} else {
			// An observer may take over before the leader finishes deleting.
			_, err = d.js.ConsumerInfo(config.StreamName, name)
		}
		if errors.Is(err, nats.ErrConsumerNotFound) || errors.Is(err, nats.ErrStreamNotFound) {
			continue
		}
		if !isLeader || err != nil {
			nextSubs.Insert(uid)
		}
		if err != nil {
			subErrs.AddError(uid, fmt.Errorf("reconcile removal of consumer %s: %w", name, err))
		}
	}

	if len(nextSubs) == 0 {
		delete(d.channelSubscribers, channelNamespacedName)
	} else {
		d.channelSubscribers[channelNamespacedName] = nextSubs
	}
	if len(subErrs) > 0 {
		return subErrs
	}
	return nil
}

// subscribe reports whether the durable exists, even if local registration fails.
func (d *Dispatcher) subscribe(ctx context.Context, config ChannelConfig, sub Subscription, isLeader bool) (bool, error) {
	consumer := d.consumers[sub.UID]
	info, err := d.ensureConsumer(config, sub, isLeader)
	if err != nil {
		if consumer != nil {
			// Use the current destination even when JetStream rejects an update.
			consumer.UpdateSubscription(&config, sub)
		} else if !isLeader && errors.Is(err, nats.ErrConsumerNotFound) {
			// The leader has yet to create the durable.
			return false, nil
		}
		return info != nil, fmt.Errorf("reconcile consumer %s: %w", sub.UID, err)
	}

	sub.ackWait = info.Config.AckWait
	pull, isPull := consumer.(*PullConsumer)
	rebind := isPull && !pull.natsConsumer.IsValid()
	if consumer != nil && !rebind {
		consumer.UpdateSubscription(&config, sub)
		return true, nil
	}

	if info.Config.DeliverSubject != "" {
		consumer, err = d.bindPushConsumer(ctx, config, sub, info)
	} else {
		consumer, err = d.bindPullConsumer(ctx, config, sub, info)
	}
	if err != nil {
		return true, err
	}
	if rebind {
		// Keep the old handle until the replacement has started.
		_ = pull.Close()
	}
	d.consumers[sub.UID] = consumer
	return true, nil
}

func (d *Dispatcher) ensureConsumer(config ChannelConfig, sub Subscription, isLeader bool) (*nats.ConsumerInfo, error) {
	name := d.consumerNameFunc(string(sub.UID))
	info, err := d.js.ConsumerInfo(config.StreamName, name)
	if !isLeader || (err != nil && !errors.Is(err, nats.ErrConsumerNotFound)) {
		return info, err
	}

	template := config.ConsumerConfigTemplate
	if err == nil {
		// An existing durable cannot switch between push and pull.
		cfg := buildConsumerConfig(name, info.Config.DeliverSubject, template, sub)
		updated, err := d.js.UpdateConsumer(config.StreamName, cfg)
		if err != nil {
			// Keep the durable visible to cleanup even on the first reconciliation.
			return info, err
		}
		return updated, nil
	}

	// A recreated durable must match any surviving local binding.
	push := template == nil || template.ConsumerType != v1alpha1.PullConsumerType
	if local := d.consumers[sub.UID]; local != nil {
		push = local.ConsumerType() == PushConsumerType
	}
	var subject string
	if push {
		subject = d.consumerSubjectFunc(config.Namespace, config.Name, string(sub.UID))
	}
	return d.js.AddConsumer(config.StreamName, buildConsumerConfig(name, subject, template, sub))
}

func (d *Dispatcher) bindPushConsumer(ctx context.Context, config ChannelConfig, sub Subscription, info *nats.ConsumerInfo) (*PushConsumer, error) {
	meter := otel.GetMeterProvider().Meter(scopeName)
	duration, err := meter.Float64Histogram(
		"kn.eventing.dispatch.duration",
		metric.WithDescription("The duration to dispatch the event"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(latencyBounds...),
	)
	if err != nil {
		return nil, fmt.Errorf("set up dispatch duration metric: %w", err)
	}
	push := &PushConsumer{
		sub:              sub,
		dispatcher:       d.dispatcher,
		channelNamespace: config.Namespace,
		channelName:      config.Name,
		logger:           logging.FromContext(ctx),
		tracer:           otel.GetTracerProvider().Tracer(scopeName),
		dispatchDuration: duration,
	}
	push.ctx, push.cancelDeadLetter = jsutils.WithDeadLetterCancel(ctx)
	push.jsSub, err = d.js.QueueSubscribe(info.Config.DeliverSubject, info.Config.DeliverGroup, push.MsgHandler,
		nats.Bind(info.Stream, info.Name), nats.ManualAck())
	if err != nil {
		push.cancelDeadLetter(err)
		return nil, fmt.Errorf("bind push consumer %s: %w", info.Name, err)
	}
	return push, nil
}

func (d *Dispatcher) bindPullConsumer(ctx context.Context, config ChannelConfig, sub Subscription, info *nats.ConsumerInfo) (*PullConsumer, error) {
	subject := info.Config.FilterSubject
	if subject == "" {
		subject = ">"
	}
	binding, err := d.js.PullSubscribe(subject, info.Config.Durable, nats.Bind(info.Stream, info.Name), nats.ManualAck())
	if err != nil {
		return nil, fmt.Errorf("bind pull consumer %s: %w", info.Name, err)
	}
	pull, err := NewPullConsumer(ctx, binding, sub, d.dispatcher, &config)
	if err != nil {
		_ = binding.Unsubscribe()
		return nil, fmt.Errorf("create pull consumer: %w", err)
	}
	// Mark it started before a concurrent Close can see it. The fetch loop
	// must never hold the dispatcher reconciliation lock.
	if err := pull.checkStart(); err != nil {
		_ = binding.Unsubscribe()
		return nil, err
	}
	go func() {
		if err := pull.run(); err != nil {
			pull.logger.Errorw("pull subscription closed", zap.Error(err))
		}
	}()
	return pull, nil
}

func (d *Dispatcher) messageReceiver(ctx context.Context, ch eventingchannels.ChannelReference, event event.Event, _ nethttp.Header) error {
	message := binding.ToMessage(&event)

	logger := logging.FromContext(ctx)
	logger.Debugw("received message from HTTP receiver", zap.Any("event", event))

	eventID := commonce.IDExtractorTransformer("")

	transformers := append([]binding.Transformer{&eventID},
		tracing.SerializeTraceTransformers(ctx)...,
	)

	ctx = ce.WithEncodingStructured(ctx)
	writer := new(bytes.Buffer)
	if _, err := cejs.WriteMsg(ctx, message, writer, transformers...); err != nil {
		logger.Error("failed to write binding.Message to bytes.Buffer")
		return err
	}

	subject := d.publishSubjectFunc(ch.Namespace, ch.Name)
	logger = logger.With(zap.String("msg_id", string(eventID)))
	logger.Debugw("parsed message into JetStream encoding, publishing to subject", zap.String("subj", subject))

	// publish the message, passing the cloudevents ID as the MsgId so that we can benefit from detecting duplicate
	// messages
	_, err := d.js.Publish(subject, writer.Bytes(), nats.MsgId(string(eventID)))
	if err != nil {
		logger.Errorw("failed to publish message", zap.Error(err))
		return err
	}

	logger.Debugw("successfully published message to JetStream")
	return nil
}

func (d *Dispatcher) getChannelReferenceFromHost(host string) (eventingchannels.ChannelReference, error) {
	cr, ok := d.hostToChannelMap.Load(host)
	if !ok {
		return eventingchannels.ChannelReference{}, eventingchannels.UnknownHostError(host)
	}
	return cr.(eventingchannels.ChannelReference), nil
}
