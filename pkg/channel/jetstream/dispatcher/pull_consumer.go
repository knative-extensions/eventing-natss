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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"time"

	cejs "github.com/cloudevents/sdk-go/protocol/nats_jetstream/v2"
	"github.com/cloudevents/sdk-go/v2/binding"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"k8s.io/apimachinery/pkg/types"

	jsutils "knative.dev/eventing-natss/pkg/channel/jetstream/utils"
	"knative.dev/eventing-natss/pkg/tracing"

	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
	"knative.dev/eventing/pkg/kncloudevents"
	"knative.dev/eventing/pkg/observability"
	eventingtracing "knative.dev/eventing/pkg/tracing"
	"knative.dev/pkg/logging"
)

const (
	fetchBatchSizeEnv = "FETCH_BATCH_SIZE"
)

var (
	// FetchBatchSize is the number of messages that will be fetched from JetStream in a single
	// request. This can be configured via the FETCH_BATCH_SIZE environment variable.
	//
	// If you expect to process a high-volume of messages, you may want to increase this number to
	// reduce the number of requests made to JetStream.
	FetchBatchSize = 32

	FetchMaxWaitDefault = 200 * time.Millisecond
)

func init() {
	fetchSize, err := strconv.Atoi(os.Getenv(fetchBatchSizeEnv))
	if err == nil && fetchSize > 0 {
		FetchBatchSize = fetchSize
	}
}

type PullConsumer struct {
	dispatcher       *kncloudevents.Dispatcher
	channelNamespace string
	channelName      string
	dispatchDuration metric.Float64Histogram
	tracer           trace.Tracer

	natsConsumer *nats.Subscription

	logger *zap.SugaredLogger

	sub   Subscription
	subMu sync.RWMutex

	lifecycleMu sync.Mutex
	started     bool
	closing     chan struct{}
	closed      chan struct{}
}

func NewPullConsumer(ctx context.Context, consumer *nats.Subscription, subscription Subscription, dispatcher *kncloudevents.Dispatcher, channelConfig *ChannelConfig) (*PullConsumer, error) {
	if subscription.ackWait == 0 {
		info, err := consumer.ConsumerInfo()
		if err != nil {
			return nil, fmt.Errorf("get pull consumer info: %w", err)
		}
		subscription.ackWait = info.Config.AckWait
	}
	updatePullSubscriptionConfig(channelConfig, &subscription)

	tp := otel.GetTracerProvider()
	mp := otel.GetMeterProvider()

	c := &PullConsumer{
		dispatcher:       dispatcher,
		channelNamespace: channelConfig.Namespace,
		channelName:      channelConfig.Name,
		tracer:           tp.Tracer(scopeName),

		natsConsumer: consumer,
		logger:       logging.FromContext(ctx),
		sub:          subscription,

		closing: make(chan struct{}),
		closed:  make(chan struct{}),
	}

	meter := mp.Meter(scopeName)
	var err error
	c.dispatchDuration, err = meter.Float64Histogram(
		"kn.eventing.dispatch.duration",
		metric.WithDescription("The duration to dispatch the event"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(latencyBounds...),
	)
	if err != nil {
		return nil, err
	}

	return c, nil
}

func (c *PullConsumer) ConsumerType() ConsumerType {
	return PullConsumerType
}

// Start blocks until Close or the loss of the underlying subscription.
// Dispatcher registration starts the same loop asynchronously.
func (c *PullConsumer) Start() error {
	if err := c.checkStart(); err != nil {
		return err
	}
	return c.run()
}

func (c *PullConsumer) run() error {
	defer close(c.closed)

	ctx := logging.WithLogger(context.Background(), c.logger)

	var wg sync.WaitGroup

	// Cancel active requests before waiting for the handlers to exit.
	defer wg.Wait()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(ErrConsumerClosed)

	var nextWarning time.Time
	for {
		select {
		case <-c.closing:
			return nil
		default:
		}
		c.subMu.RLock()
		sub := c.sub
		c.subMu.RUnlock()
		batch, err := c.natsConsumer.FetchBatch(sub.PullSubscription.FetchBatchSize, nats.MaxWait(sub.PullSubscription.FetchMaxWait))
		if err == nil {
			if err := c.consumeMessages(ctx, batch, &wg); err != nil {
				return nil
			}
			err = batch.Error()
		}
		if err == nil || errors.Is(err, nats.ErrTimeout) {
			nextWarning = time.Time{}
			continue
		}
		if errors.Is(err, nats.ErrConnectionClosed) || errors.Is(err, nats.ErrBadSubscription) {
			return err
		}
		if time.Now().After(nextWarning) {
			c.logger.Warnw("Failed to fetch messages", zap.Error(err), zap.String("consumer", sub.Name))
			nextWarning = time.Now().Add(time.Minute)
		}
		select {
		case <-c.closing:
			return nil
		case <-time.After(FetchMaxWaitDefault):
		}
	}
}

func (c *PullConsumer) consumeMessages(ctx context.Context, batch nats.MessageBatch, wg *sync.WaitGroup) error {
	for {
		select {
		case natsMsg, ok := <-batch.Messages():
			if !ok {
				return nil
			}

			wg.Add(1)

			go func() {
				defer wg.Done()
				ctx := logging.WithLogger(ctx, c.logger.With(zap.String("msg_id", natsMsg.Header.Get(nats.MsgIdHdr))))

				c.handleMessage(ctx, natsMsg)
			}()
		case <-c.closing:
			return io.EOF
		}
	}
}

func (c *PullConsumer) UpdateSubscription(config *ChannelConfig, sub Subscription) {
	c.subMu.Lock()
	defer c.subMu.Unlock()

	if sub.ackWait == 0 {
		sub.ackWait = c.sub.ackWait
		sub.renewalWindow = c.sub.renewalWindow
	}
	updatePullSubscriptionConfig(config, &sub)
	c.sub = sub
}

func updatePullSubscriptionConfig(config *ChannelConfig, sub *Subscription) {
	pull := &PullSubscription{FetchBatchSize: FetchBatchSize, FetchMaxWait: FetchMaxWaitDefault}
	if template := config.ConsumerConfigTemplate; template != nil {
		if template.FetchBatchSize > 0 {
			pull.FetchBatchSize = template.FetchBatchSize
		}
		if template.FetchMaxWait.Duration > 0 {
			pull.FetchMaxWait = template.FetchMaxWait.Duration
		}
	}
	sub.PullSubscription = pull
}

func (c *PullConsumer) handleMessage(ctx context.Context, msg *nats.Msg) {
	// In-flight requests keep their original destinations. Release the
	// lock before HTTP I/O so updates can proceed across all channels.
	c.subMu.RLock()
	sub := c.sub
	c.subMu.RUnlock()

	ctx = jsutils.WithDeliveryContext(ctx, sub.ackWait, sub.renewalWindow)
	ctx, finish := context.WithTimeout(ctx, sub.ackWait)
	defer finish()

	logger := logging.FromContext(ctx)

	if logger.Desugar().Core().Enabled(zap.DebugLevel) {
		var debugKVs []interface{}
		if meta, err := msg.Metadata(); err == nil {
			debugKVs = append(debugKVs, zap.Any("msg_metadata", meta))
		}

		logger.Debugw("received message from JetStream consumer", debugKVs...)
	}

	message := cejs.NewMessage(msg)
	if message.ReadEncoding() == binding.EncodingUnknown {
		logger.Errorw("received a message with unknown encoding")
		return
	}

	event := tracing.ConvertNatsMsgToEvent(c.logger.Desugar(), msg)
	additionalHeaders := tracing.ConvertEventToHttpHeader(event)

	ctx = observability.WithChannelLabels(ctx, types.NamespacedName{Name: c.channelName, Namespace: c.channelNamespace})
	ctx = observability.WithMessagingLabels(
		ctx,
		eventingtracing.SubscriptionMessagingDestination(
			types.NamespacedName{
				Name:      sub.Name,
				Namespace: sub.Namespace,
			},
		),
		"send",
	)
	ctx = observability.WithMinimalEventLabels(ctx, event)

	ctx = tracing.ParseSpanContext(ctx, event)
	ctx, span := c.tracer.Start(ctx, jsmChannel+"-"+string(sub.UID))
	defer func() {
		if span.IsRecording() {
			// add full event labels here so that they only populate the span, and not any metrics
			ctx = observability.WithEventLabels(ctx, event)
			labeler, _ := otelhttp.LabelerFromContext(ctx)
			span.SetAttributes(labeler.Get()...)
		}
		span.End()
	}()

	te := TypeExtractorTransformer("")

	dispatchExecutionInfo, err := SendMessage(
		c.dispatcher,
		ctx,
		message,
		sub.Subscriber,
		sub.ackWait,
		msg,
		WithReply(sub.Reply.DeepCopy()),
		WithDeadLetterSink(sub.DeadLetter.DeepCopy()),
		WithRetryConfig(sub.RetryConfig),
		WithTransformers(&te),
		WithHeader(additionalHeaders),
	)

	labeler, _ := otelhttp.LabelerFromContext(ctx)

	c.dispatchDuration.Record(
		ctx,
		dispatchExecutionInfo.Duration.Seconds(),
		metric.WithAttributes(labeler.Get()...),
	)

	if err != nil {
		logger.Errorw("failed to forward message to downstream subscriber",
			zap.Error(err),
			zap.Any("dispatch_resp_code", dispatchExecutionInfo.ResponseCode))
		return
	}

	logger.Debugw("dispatched message to subscriber",
		zap.Int("response_code", dispatchExecutionInfo.ResponseCode))
}

func (c *PullConsumer) Close() error {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()

	if !c.started {
		return ErrConsumerClosed
	}
	close(c.closing)
	<-c.closed
	c.started = false
	if c.natsConsumer.IsDraining() || !c.natsConsumer.IsValid() {
		return nil
	}
	return c.natsConsumer.Unsubscribe()
}

// checkStart ensures that the consumer is not already running and marks it as started.
func (c *PullConsumer) checkStart() error {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()

	select {
	case <-c.closing:
		return ErrConsumerClosed
	default:
	}
	if !c.natsConsumer.IsValid() {
		return ErrConsumerClosed
	}
	if c.started {
		return errors.New("consumer already started")
	}

	c.started = true

	return nil
}
