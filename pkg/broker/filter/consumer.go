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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	duckv1 "knative.dev/pkg/apis/duck/v1"
	"knative.dev/pkg/logging"

	eventingv1 "knative.dev/eventing/pkg/apis/eventing/v1"
	"knative.dev/eventing/pkg/auth"
	"knative.dev/eventing/pkg/eventingtls"
	"knative.dev/eventing/pkg/kncloudevents"

	brokerutils "knative.dev/eventing-natss/pkg/broker/utils"
)

// otelScope is the OTel instrumentation scope used for the broker filter's
// tracer and meter. Channel parity: dispatch.duration histogram is named the
// same as the channel's (kn.eventing.dispatch.duration) so they aggregate.
const otelScope = "knative.dev/eventing-natss/pkg/broker/filter"

// dispatchAttemptsMetric is the name of the counter of subscriber and dead
// letter sink deliveries.
const dispatchAttemptsMetric = "kn.eventing.broker.filter.dispatch.attempts"

// latencyBounds are the explicit histogram bucket boundaries (in seconds) for
// the dispatch.duration metric. They must match upstream eventing's channel
// dispatcher (pkg/channel/fanout) so the shared kn.eventing.dispatch.duration
// metric aggregates cleanly across channels and brokers.
var latencyBounds = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}

const (
	// DefaultFetchBatchSize is the default number of messages to fetch in each batch
	DefaultFetchBatchSize = 10
	// DefaultFetchTimeout is the default timeout for fetching messages
	DefaultFetchTimeout = 200 * time.Millisecond
	// DefaultMaxConcurrency is the default per-trigger maximum number of messages
	// dispatched concurrently. Should be >= FetchBatchSize so a full batch always
	// has available slots and is never left fetched-but-unprocessed with its
	// AckWait ticking. Individual triggers can override this via the
	// TriggerMaxConcurrencyAnnotation annotation.
	DefaultMaxConcurrency = 20

	// TriggerMaxConcurrencyAnnotation is the annotation key on a Trigger that
	// overrides the per-trigger dispatch concurrency limit. Must be a positive
	// integer; absent or invalid values fall back to DefaultMaxConcurrency (or
	// the value set via CONSUMER_MAX_CONCURRENCY on the filter deployment).
	TriggerMaxConcurrencyAnnotation = "natsjetstream.eventing.knative.dev/max-concurrency"

	// TriggerFetchBatchSizeAnnotation is the annotation key on a Trigger that
	// overrides the number of messages fetched from JetStream in each pull
	// request. Must be a positive integer; absent or invalid values fall back
	// to DefaultFetchBatchSize (or CONSUMER_FETCH_BATCH_SIZE on the filter
	// deployment).
	TriggerFetchBatchSizeAnnotation = "natsjetstream.eventing.knative.dev/fetch-batch-size"

	// TriggerFetchTimeoutAnnotation is the annotation key on a Trigger that
	// overrides how long a fetch request waits for messages before returning
	// empty. Must be a valid Go duration string (e.g. "500ms", "1s"); absent
	// or invalid values fall back to DefaultFetchTimeout (or
	// CONSUMER_FETCH_TIMEOUT on the filter deployment).
	TriggerFetchTimeoutAnnotation = "natsjetstream.eventing.knative.dev/fetch-timeout"

	forcedDispatchGracePeriod = 2 * time.Second
)

var ErrConsumerManagerClosed = errors.New("consumer manager is shutting down")

// ConsumerManagerConfig holds configuration for the ConsumerManager
type ConsumerManagerConfig struct {
	// FetchBatchSize is the number of messages to fetch in each batch.
	// Defaults to DefaultFetchBatchSize if not set.
	FetchBatchSize int

	// FetchTimeout is the timeout for fetching messages.
	// Defaults to DefaultFetchTimeout if not set.
	FetchTimeout time.Duration

	// MaxConcurrency is the default per-trigger maximum number of messages
	// dispatched concurrently. Individual triggers can override this via the
	// TriggerMaxConcurrencyAnnotation annotation.
	// Defaults to DefaultMaxConcurrency if not set.
	MaxConcurrency int
}

// ConsumerManager manages JetStream consumer subscriptions for triggers
type ConsumerManager struct {
	logger *zap.SugaredLogger
	ctx    context.Context
	cancel context.CancelFunc

	js   nats.JetStreamContext
	conn *nats.Conn

	// Configuration
	fetchBatchSize        int
	fetchTimeout          time.Duration
	defaultMaxConcurrency int

	// Event dispatcher
	dispatcher *kncloudevents.Dispatcher

	// Observability instruments. Resolved from the global OTel providers in
	// NewConsumerManager; passed to each TriggerHandler. The inflight gauge
	// is registered once and walks m.subscriptions on each collection cycle.
	tracer           trace.Tracer
	dispatchDuration metric.Float64Histogram
	processDuration  metric.Float64Histogram
	dispatchAttempts metric.Int64Counter

	// Map of trigger UID to subscription
	subscriptions map[string]*TriggerSubscription
	// Operations serialize calls for the same trigger and keep cleanup from
	// overtaking an admitted update, deletion, or subscription construction.
	// Shutdown waits for them, so a deletion that already removed its
	// subscription from the map still finishes its own teardown.
	operations map[string]chan struct{}
	mu         sync.RWMutex
	// shutdownStarted is closed under mu when Shutdown or Close begins.
	shutdownStarted chan struct{}
}

type pullSubscription interface {
	Fetch(ctx context.Context, batch int) ([]*nats.Msg, error)
	Unsubscribe() error
}

type natsPullSubscription struct {
	*nats.Subscription
}

func (s natsPullSubscription) Fetch(ctx context.Context, batch int) ([]*nats.Msg, error) {
	return s.Subscription.Fetch(batch, nats.Context(ctx))
}

// TriggerSubscription holds the subscription and handler for a trigger
type TriggerSubscription struct {
	trigger        *eventingv1.Trigger
	subscription   pullSubscription
	handler        *TriggerHandler
	streamName     string
	consumerName   string
	fetchBatchSize int
	fetchTimeout   time.Duration
	maxConcurrency int
	// sem is a per-trigger counting semaphore. A slot is acquired before
	// spawning each dispatch goroutine and released when it exits, bounding
	// the number of concurrent in-flight HTTP calls for this trigger and
	// providing backpressure to its fetch loop. Replaced wholesale when
	// max-concurrency changes; old in-flight goroutines keep releasing into
	// the channel they captured.
	sem chan struct{}
	// dispatchCtx parents the per-message context used for each in-flight
	// HTTP call. It lives for the subscription's full lifetime so that
	// restarting the fetch loop on an annotation change does not cancel
	// in-progress dispatches.
	dispatchCtx    context.Context
	dispatchCancel context.CancelFunc
	// stop keeps the current fetch loop from sending another pull request but
	// lets an in-progress Fetch run to its deadline. Graceful shutdown uses it:
	// an interrupted pull request stays open on the server, which keeps
	// filling it until Unsubscribe, and nothing would read those messages.
	stop context.CancelFunc
	// cancel stops the current fetch loop only, interrupting an in-progress
	// Fetch. A new fetch loop with new parameters can be started after done
	// closes.
	cancel context.CancelFunc
	// done is closed by the current fetch loop as soon as it returns.
	// Restart waits on this before starting a new fetch loop on the same
	// pull subscription.
	done chan struct{}
	// inflight tracks every dispatch goroutine spawned by any fetch loop
	// for this subscription. UnsubscribeTrigger waits on it so the NATS
	// subscription and trigger handler are not torn down while a dispatch
	// goroutine is still using them (msg.Ack, the handler's configuration).
	inflight sync.WaitGroup
}

// NewConsumerManager creates a new consumer manager. ctx only supplies values;
// Shutdown or Close, not ctx cancellation, ends the manager's lifetime.
func NewConsumerManager(ctx context.Context, conn *nats.Conn, js nats.JetStreamContext, config *ConsumerManagerConfig) *ConsumerManager {
	ctx = context.WithoutCancel(ctx)
	logger := logging.FromContext(ctx)
	runCtx, runCancel := context.WithCancel(ctx)

	// Create OIDC token provider and dispatcher
	oidcTokenProvider := auth.NewOIDCTokenProvider(ctx)
	dispatcher := kncloudevents.NewDispatcher(eventingtls.ClientConfig{}, oidcTokenProvider)

	// Apply defaults
	fetchBatchSize := DefaultFetchBatchSize
	fetchTimeout := DefaultFetchTimeout
	maxConcurrency := DefaultMaxConcurrency

	if config != nil {
		if config.FetchBatchSize > 0 {
			fetchBatchSize = config.FetchBatchSize
		}
		if config.FetchTimeout > 0 {
			fetchTimeout = config.FetchTimeout
		}
		if config.MaxConcurrency > 0 {
			maxConcurrency = config.MaxConcurrency
		}
	}

	// Resolve tracer + meter from the global OTel providers. When no real
	// provider is registered these are no-ops, so this is safe to call
	// unconditionally regardless of how the host wires observability.
	tracer := otel.GetTracerProvider().Tracer(otelScope)
	meter := otel.GetMeterProvider().Meter(otelScope)
	dispatchDuration, err := meter.Float64Histogram(
		"kn.eventing.dispatch.duration",
		metric.WithDescription("The duration to dispatch the event"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(latencyBounds...),
	)
	if err != nil {
		logger.Warnw("failed to create dispatch duration histogram; metric will be skipped", zap.Error(err))
		dispatchDuration = nil
	}

	processDuration, err := meter.Float64Histogram(
		"kn.eventing.broker.filter.process.duration",
		metric.WithDescription("The duration of pre-dispatch processing (message decode and filter evaluation)"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(latencyBounds...),
	)
	if err != nil {
		logger.Warnw("failed to create process duration histogram; metric will be skipped", zap.Error(err))
		processDuration = nil
	}

	dispatchAttempts, err := meter.Int64Counter(
		dispatchAttemptsMetric,
		metric.WithDescription("Subscriber and dead letter sink deliveries by delivery result"),
		metric.WithUnit("{attempt}"),
	)
	if err != nil {
		logger.Warnw("failed to create dispatch attempts counter; metric will be skipped", zap.Error(err))
		dispatchAttempts = nil
	}

	cm := &ConsumerManager{
		logger:                logger,
		ctx:                   runCtx,
		cancel:                runCancel,
		js:                    js,
		conn:                  conn,
		fetchBatchSize:        fetchBatchSize,
		fetchTimeout:          fetchTimeout,
		defaultMaxConcurrency: maxConcurrency,
		dispatcher:            dispatcher,
		tracer:                tracer,
		dispatchDuration:      dispatchDuration,
		processDuration:       processDuration,
		dispatchAttempts:      dispatchAttempts,
		subscriptions:         make(map[string]*TriggerSubscription),
		operations:            make(map[string]chan struct{}),
		shutdownStarted:       make(chan struct{}),
	}

	// Observable gauge: in-flight dispatches per trigger. len(sem) is the
	// number of currently-held semaphore slots, which equals the number of
	// dispatch goroutines this trigger has in flight. Read under m.mu so the
	// subscription map is stable while the callback iterates.
	if _, err := meter.Int64ObservableGauge(
		"kn.eventing.broker.filter.dispatches.inflight",
		metric.WithDescription("Current number of in-flight dispatch goroutines per trigger"),
		metric.WithInt64Callback(func(_ context.Context, obs metric.Int64Observer) error {
			cm.mu.RLock()
			defer cm.mu.RUnlock()
			for _, sub := range cm.subscriptions {
				obs.Observe(int64(len(sub.sem)), sub.handler.metricAttrs)
			}
			return nil
		}),
	); err != nil {
		logger.Warnw("failed to register inflight observable gauge; metric will be skipped", zap.Error(err))
	}

	return cm
}

// parseTriggerAnnotationInt reads key from annotations as a positive int,
// returning defaultVal (with a warning log) when absent, non-numeric, or <= 0.
func parseTriggerAnnotationInt(annotations map[string]string, key string, defaultVal int, logger *zap.SugaredLogger) int {
	ann := annotations[key]
	if ann == "" {
		return defaultVal
	}
	n, err := strconv.Atoi(ann)
	if err != nil || n <= 0 {
		logger.Warnw("invalid annotation value, using default",
			zap.String("key", key),
			zap.String("annotation", ann),
			zap.Int("default", defaultVal),
		)
		return defaultVal
	}
	return n
}

// parseTriggerAnnotationDuration reads key from annotations as a positive
// duration, returning defaultVal (with a warning log) when absent, unparseable, or <= 0.
func parseTriggerAnnotationDuration(annotations map[string]string, key string, defaultVal time.Duration, logger *zap.SugaredLogger) time.Duration {
	ann := annotations[key]
	if ann == "" {
		return defaultVal
	}
	d, err := time.ParseDuration(ann)
	if err != nil || d <= 0 {
		logger.Warnw("invalid annotation value, using default",
			zap.String("key", key),
			zap.String("annotation", ann),
			zap.Duration("default", defaultVal),
		)
		return defaultVal
	}
	return d
}

// SubscribeTrigger creates a pull-based subscription for a trigger's consumer
func (m *ConsumerManager) SubscribeTrigger(
	trigger *eventingv1.Trigger,
	broker *eventingv1.Broker,
	subscriber duckv1.Addressable,
	brokerIngressURL *duckv1.Addressable,
	deadLetterSink *duckv1.Addressable,
	retryConfig *kncloudevents.RetryConfig,
	noRetryConfig *kncloudevents.RetryConfig,
) error {
	triggerUID := string(trigger.UID)
	finishOperation, err := m.beginTriggerOperation(triggerUID)
	if err != nil {
		return err
	}
	defer finishOperation()

	logger := m.logger.With(
		zap.String("trigger", trigger.Name),
		zap.String("namespace", trigger.Namespace),
		zap.String("trigger_uid", triggerUID),
	)

	// Check if we already have a subscription for this trigger.
	// The handler's configuration can be swapped in place — the NATS pull
	// subscription is bound to (stream, consumer) which are derived from
	// the immutable (broker, trigger UID) and never change. The fetch loop,
	// however, captures its parameters at start, so a change to any of the
	// three fetch-related annotations requires restarting it.
	m.mu.RLock()
	existing := m.subscriptions[triggerUID]
	m.mu.RUnlock()
	if existing != nil {
		existing.handler.Update(trigger, subscriber, brokerIngressURL, deadLetterSink, retryConfig, noRetryConfig)

		newBatch := parseTriggerAnnotationInt(trigger.Annotations, TriggerFetchBatchSizeAnnotation, m.fetchBatchSize, logger)
		newTimeout := parseTriggerAnnotationDuration(trigger.Annotations, TriggerFetchTimeoutAnnotation, m.fetchTimeout, logger)
		newMaxConc := parseTriggerAnnotationInt(trigger.Annotations, TriggerMaxConcurrencyAnnotation, m.defaultMaxConcurrency, logger)

		if newBatch == existing.fetchBatchSize &&
			newTimeout == existing.fetchTimeout &&
			newMaxConc == existing.maxConcurrency {
			logger.Debugw("trigger subscription updated in place")
			return nil
		}

		logger.Infow("fetch parameters changed, restarting fetch loop",
			zap.Int("old_batch_size", existing.fetchBatchSize),
			zap.Int("new_batch_size", newBatch),
			zap.Duration("old_fetch_timeout", existing.fetchTimeout),
			zap.Duration("new_fetch_timeout", newTimeout),
			zap.Int("old_max_concurrency", existing.maxConcurrency),
			zap.Int("new_max_concurrency", newMaxConc),
		)

		// Stop the current fetch loop and wait until it has stopped calling
		// Fetch. Two goroutines must not overlap on the same pull subscription.
		// Canceling the fetch context also interrupts an in-progress Fetch. The
		// loop still dispatches what that Fetch returned, and messages the
		// server delivers into the interrupted pull request stay buffered on
		// the shared subscription for the next loop's first Fetch. In-flight
		// dispatches use existing.dispatchCtx and keep running uninterrupted.
		existing.cancel()
		<-existing.done

		m.mu.Lock()
		defer m.mu.Unlock()
		if m.closingLocked() {
			return ErrConsumerManagerClosed
		}
		existing.fetchBatchSize = newBatch
		existing.fetchTimeout = newTimeout
		existing.maxConcurrency = newMaxConc
		m.startFetchLoopLocked(existing, logger)
		return nil
	}

	// Create the trigger handler
	handler, err := NewTriggerHandler(
		m.ctx,
		trigger,
		subscriber,
		brokerIngressURL,
		deadLetterSink,
		retryConfig,
		noRetryConfig,
		m.dispatcher,
		m.tracer,
		m.dispatchDuration,
		m.processDuration,
		m.dispatchAttempts,
	)
	if err != nil {
		return fmt.Errorf("failed to create trigger handler: %w", err)
	}

	// Derive stream and consumer names
	streamName := brokerutils.BrokerStreamName(broker)
	consumerName := brokerutils.TriggerConsumerName(triggerUID)

	// Verify that the consumer exists
	_, err = m.js.ConsumerInfo(streamName, consumerName)
	if err != nil {
		handler.Cleanup()
		if errors.Is(err, nats.ErrConsumerNotFound) {
			return fmt.Errorf("consumer %s not found in stream %s: trigger controller may not have reconciled yet", consumerName, streamName)
		}
		return fmt.Errorf("failed to get consumer info: %w", err)
	}

	// Resolve per-trigger fetch parameters.
	// Trigger annotations take precedence; absent or invalid values fall back
	// to the manager defaults set via env vars on the filter deployment.
	fetchBatchSize := parseTriggerAnnotationInt(trigger.Annotations, TriggerFetchBatchSizeAnnotation, m.fetchBatchSize, logger)
	fetchTimeout := parseTriggerAnnotationDuration(trigger.Annotations, TriggerFetchTimeoutAnnotation, m.fetchTimeout, logger)
	maxConcurrency := parseTriggerAnnotationInt(trigger.Annotations, TriggerMaxConcurrencyAnnotation, m.defaultMaxConcurrency, logger)

	// Get the filter subject from the consumer's configuration
	filterSubject := brokerutils.BrokerPublishSubjectName(broker.Namespace, broker.Name) + ".>"

	logger.Infow("creating pull subscription for trigger consumer",
		zap.String("stream", streamName),
		zap.String("consumer", consumerName),
		zap.String("filter_subject", filterSubject),
	)

	// Create pull subscription bound to the existing consumer
	sub, err := m.js.PullSubscribe(
		filterSubject,
		consumerName,
		nats.Bind(streamName, consumerName),
	)
	if err != nil {
		handler.Cleanup()
		return fmt.Errorf("failed to create pull subscription: %w", err)
	}

	// dispatchCtx survives fetch-loop restart and parents per-message msgCtx.
	dispatchCtx, dispatchCancel := context.WithCancel(m.ctx)

	// Store the subscription
	ts := &TriggerSubscription{
		trigger:        trigger,
		subscription:   natsPullSubscription{Subscription: sub},
		handler:        handler,
		streamName:     streamName,
		consumerName:   consumerName,
		fetchBatchSize: fetchBatchSize,
		fetchTimeout:   fetchTimeout,
		maxConcurrency: maxConcurrency,
		dispatchCtx:    dispatchCtx,
		dispatchCancel: dispatchCancel,
	}
	m.mu.Lock()
	if m.closingLocked() {
		m.mu.Unlock()
		dispatchCancel()
		if err := ts.finalize(); err != nil {
			logger.Warnw("failed to unsubscribe after shutdown started", zap.Error(err))
		}
		return ErrConsumerManagerClosed
	}
	defer m.mu.Unlock()
	m.subscriptions[triggerUID] = ts

	logger.Infow("starting fetch loop",
		zap.Int("fetch_batch_size", fetchBatchSize),
		zap.Duration("fetch_timeout", fetchTimeout),
		zap.Int("max_concurrency", maxConcurrency),
	)

	// Start the message fetch loop
	m.startFetchLoopLocked(ts, logger)

	logger.Infow("successfully started pull subscription for trigger consumer")
	return nil
}

// startFetchLoopLocked starts a fetch loop with ts's current fetch parameters
// (must be called with m.mu held, so shutdown snapshots see its stop, cancel,
// and done).
func (m *ConsumerManager) startFetchLoopLocked(ts *TriggerSubscription, logger *zap.SugaredLogger) {
	fetchCtx, fetchCancel := context.WithCancel(ts.dispatchCtx)
	stopCtx, stopFetch := context.WithCancel(fetchCtx)
	ts.sem = make(chan struct{}, ts.maxConcurrency)
	ts.stop = stopFetch
	ts.cancel = fetchCancel
	ts.done = make(chan struct{})

	go m.fetchLoop(stopCtx, fetchCtx, ts, logger)
}

// fetchLoop continuously fetches messages from the pull consumer and dispatches
// them concurrently. Before each fetch it checks how many semaphore slots are
// free and requests at most that many messages. This guarantees every fetched
// message acquires its slot within microseconds — no message sits fetched-but-
// unprocessed with JetStream's AckWait clock already running. When all slots
// are occupied the loop waits one fetchTimeout before re-checking, leaving
// messages safely in the stream. Each dispatch runs in ts.dispatchCtx, which
// is cancelled only when the subscription stops. The handler bounds each
// request with the delivery timeout, which is shorter than AckWait.
//
// Three contexts govern lifetime:
//   - stopCtx stops the loop before its next pull request. An in-progress
//     Fetch runs to its deadline (used by graceful shutdown).
//   - fetchCtx, an ancestor of stopCtx, also interrupts an in-progress Fetch
//     (used by unsubscribe and restart-on-annotation-change).
//   - ts.dispatchCtx parents each in-flight msgCtx and fetchCtx. It survives a
//     fetch-loop restart so a parameter change does not abort in-progress
//     dispatches.
//
// Messages that Fetch returns are already delivered and their AckWait is
// running, so the loop dispatches all of them even when it was stopped during
// the Fetch. Dropping them would hold them until AckWait expires and spend one
// of their delivery attempts. Only when ts.dispatchCtx is already canceled, so
// no dispatch could finish, does the loop NAK them for redelivery once its
// pull request has expired.
//
// Spawned dispatches are tracked on the subscription-scoped inflight
// WaitGroup, not a local one. The fetch loop itself does not wait on
// dispatches — it closes done and returns as soon as it stops calling Fetch,
// so a restart can start a new fetch loop without delay.
func (m *ConsumerManager) fetchLoop(stopCtx, fetchCtx context.Context, ts *TriggerSubscription, logger *zap.SugaredLogger) {
	// A restart rewrites these fields only after done closes, so this
	// generation's values are fixed for the loop's lifetime.
	done, sem := ts.done, ts.sem
	fetchBatchSize, fetchTimeout := ts.fetchBatchSize, ts.fetchTimeout
	const defaultRetryDelay = 200 * time.Millisecond
	unavailableBackoff := defaultRetryDelay
	var nextUnavailableWarning time.Time
	defer close(done)

	for {
		select {
		case <-stopCtx.Done():
			logger.Debugw("fetch loop stopped")
			return
		default:
		}

		// Determine how many messages to request this round.
		// Cap the request to the number of free semaphore slots so every
		// returned message can acquire its slot immediately — keeping the time
		// between delivery and dispatch, which counts against AckWait, short.
		// fetchLoop is the only goroutine that acquires slots, so cap(sem)-len(sem) is a
		// stable lower bound: in-flight goroutines can only release slots
		// between here and the acquire, never consume new ones.
		available := cap(sem) - len(sem)
		if available == 0 {
			// All slots occupied. Wait one fetch interval so messages
			// remain in the stream, then re-check.
			select {
			case <-time.After(fetchTimeout):
			case <-stopCtx.Done():
				return
			}
			continue
		}
		batchSize := min(fetchBatchSize, available)

		requestCtx, cancelFetch := context.WithTimeout(fetchCtx, fetchTimeout)
		requestDeadline, _ := requestCtx.Deadline()
		msgs, err := ts.subscription.Fetch(requestCtx, batchSize)
		cancelFetch()
		if err != nil {
			// requestCtx is canceled only through fetchCtx, an ancestor of stopCtx,
			// so stopCtx covers context.Canceled. It also ends the loop when a
			// stopped Fetch reaches its deadline without messages.
			if stopCtx.Err() != nil {
				return
			}
			if errors.Is(err, nats.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
				unavailableBackoff = defaultRetryDelay
				nextUnavailableWarning = time.Time{}
				continue
			}
			if errors.Is(err, nats.ErrConnectionClosed) || errors.Is(err, nats.ErrBadSubscription) {
				logger.Warnw("subscription closed, stopping fetch loop", zap.Error(err))
				return
			}
			retryDelay := defaultRetryDelay
			// A bound pull subscription addresses the durable by name. Back
			// off while waiting for the Trigger controller to recreate it.
			if errors.Is(err, nats.ErrConsumerDeleted) || errors.Is(err, nats.ErrNoResponders) {
				retryDelay = unavailableBackoff
				unavailableBackoff = min(2*unavailableBackoff, 5*time.Second)

				// Trigger deletion normally removes the durable first. Warn
				// only if pulls keep failing after the initial grace period.
				if nextUnavailableWarning.IsZero() {
					logger.Debugw("consumer unavailable during fetch", zap.Error(err))
					nextUnavailableWarning = time.Now().Add(5 * time.Second)
				} else if time.Now().After(nextUnavailableWarning) {
					logger.Warnw("consumer still unavailable during fetch", zap.Error(err))
					nextUnavailableWarning = time.Now().Add(time.Minute)
				}
			} else {
				logger.Errorw("error fetching messages", zap.Error(err))
			}
			select {
			case <-time.After(retryDelay):
			case <-stopCtx.Done():
				return
			}
			continue
		}

		unavailableBackoff = defaultRetryDelay
		nextUnavailableWarning = time.Time{}
		if ts.dispatchCtx.Err() != nil {
			nakUndispatched(msgs, time.Until(requestDeadline), logger)
			return
		}
		for _, msg := range msgs {
			// Acquire a semaphore slot. This send never blocks: batchSize was
			// capped to the free slots above, and only this loop acquires them.
			sem <- struct{}{}

			ts.inflight.Add(1)
			go func() {
				defer func() {
					<-sem
					ts.inflight.Done()
				}()

				ts.handler.HandleMessage(ts.dispatchCtx, msg)
			}()
		}
	}
}

// nakUndispatched returns fetched messages that will not be dispatched so
// JetStream can redeliver them without waiting for AckWait. An interrupted
// pull request stays open on the server until it expires, and the server
// would hand an immediate redelivery straight back to it, where nothing reads
// it. delay covers the request's remaining lifetime so the redelivery goes to
// another pull request.
func nakUndispatched(msgs []*nats.Msg, delay time.Duration, logger *zap.SugaredLogger) {
	for _, msg := range msgs {
		if err := msg.NakWithDelay(delay); err != nil {
			logger.Warnw("failed to nak undispatched message", zap.Error(err))
		}
	}
}

// UnsubscribeTrigger removes a subscription for a trigger
func (m *ConsumerManager) UnsubscribeTrigger(triggerUID string) error {
	finishOperation, err := m.beginTriggerOperation(triggerUID)
	if err != nil {
		return err
	}
	defer finishOperation()

	m.mu.Lock()
	if m.closingLocked() {
		m.mu.Unlock()
		return ErrConsumerManagerClosed
	}
	sub, ok := m.subscriptions[triggerUID]
	if !ok {
		m.mu.Unlock()
		return nil
	}
	delete(m.subscriptions, triggerUID)
	m.mu.Unlock()

	logger := m.logger.With(
		zap.String("trigger", sub.trigger.Name),
		zap.String("namespace", sub.trigger.Namespace),
	)

	logger.Infow("unsubscribing from trigger consumer")

	// Stop the fetch producer first.
	sub.cancel()
	// done is the happens-before barrier that guarantees no future inflight.Add
	// can race the Wait below.
	<-sub.done
	// Only after the producer is stopped, cancel the fixed set of dispatches.
	sub.dispatchCancel()

	// Wait for every dispatch goroutine — across any fetch-loop generation —
	// to exit before tearing down the NATS subscription and trigger handler.
	// Without this wait, in-flight goroutines could race with Unsubscribe
	// (msg.Ack on a closed subscription) and with handler.Cleanup (concurrent
	// filter evaluation and cleanup). Canceling dispatchCtx interrupts subscriber
	// requests; reply forwarding, dead letter delivery and message settlement
	// have a separate deadline of one AckWait.
	sub.inflight.Wait()

	if err := sub.finalize(); err != nil {
		logger.Warnw("failed to unsubscribe", zap.Error(err))
	}

	return nil
}

// beginTriggerOperation serializes lifecycle changes for one trigger without
// holding the manager lock across NATS calls, filter updates, or dispatch joins.
func (m *ConsumerManager) beginTriggerOperation(triggerUID string) (func(), error) {
	for {
		m.mu.Lock()
		if m.closingLocked() {
			m.mu.Unlock()
			return nil, ErrConsumerManagerClosed
		}
		if pending := m.operations[triggerUID]; pending != nil {
			m.mu.Unlock()
			select {
			case <-pending:
				continue
			case <-m.shutdownStarted:
				return nil, ErrConsumerManagerClosed
			}
		}
		done := make(chan struct{})
		m.operations[triggerUID] = done
		m.mu.Unlock()
		return func() {
			m.mu.Lock()
			delete(m.operations, triggerUID)
			close(done)
			m.mu.Unlock()
		}, nil
	}
}

// closingLocked reports whether shutdown has begun. Callers hold m.mu so the
// answer stays valid while they change the subscription map.
func (m *ConsumerManager) closingLocked() bool {
	select {
	case <-m.shutdownStarted:
		return true
	default:
		return false
	}
}

// finalize runs once per subscription: by whichever of SubscribeTrigger,
// UnsubscribeTrigger, or shutdown owns it after removal from the map.
func (sub *TriggerSubscription) finalize() error {
	err := sub.subscription.Unsubscribe()
	sub.handler.Cleanup()
	return err
}

// Close cancels the run context, interrupting every fetch loop and dispatch
// immediately, then calls the single-use Shutdown operation. Production callers
// should use Runtime.Shutdown to coordinate draining and NATS cleanup.
func (m *ConsumerManager) Close() error {
	m.cancel()
	return m.Shutdown(context.Background())
}

// Shutdown stops fetching new messages, lets each in-progress pull request
// run to its deadline and dispatches what it returns, gives in-flight
// dispatches the supplied deadline to finish, and only cancels dispatches and
// pull requests during the final forcedDispatchGracePeriod. Runtime owns this
// single-use operation and coordinates concurrent callers. Subsequent calls
// return ErrConsumerManagerClosed, even if cleanup is still running.
func (m *ConsumerManager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	if m.closingLocked() {
		m.mu.Unlock()
		return ErrConsumerManagerClosed
	}
	close(m.shutdownStarted)
	subscriptions := slices.Collect(maps.Values(m.subscriptions))
	operations := slices.Collect(maps.Values(m.operations))
	m.mu.Unlock()

	return m.shutdown(ctx, subscriptions, operations)
}

func (m *ConsumerManager) shutdown(ctx context.Context, subscriptions []*TriggerSubscription, operations []chan struct{}) error {
	m.logger.Infow("closing consumer manager", zap.Int("subscription_count", len(subscriptions)))
	defer m.cancel()

	for _, sub := range subscriptions {
		sub.stop()
	}
	// A single waiter observes every producer stop before any inflight
	// WaitGroup: closing done is the barrier after which no goroutine can call
	// inflight.Add. It then waits for dispatches and captured operations, and
	// only then tears the subscriptions down.
	finalized := make(chan error, 1)
	go func() {
		for _, sub := range subscriptions {
			<-sub.done
		}
		for _, sub := range subscriptions {
			sub.inflight.Wait()
		}
		for _, done := range operations {
			<-done
		}
		err := m.finalizeSubscriptions(subscriptions)
		if err != nil {
			m.logger.Warnw("failed to clean up consumer subscriptions", zap.Error(err))
		}
		// Buffered so this goroutine can finish even after the caller times out.
		finalized <- err
	}()

	// Reserve a short interval at the end of the deadline for cancel-aware HTTP
	// handlers to exit. Shutdown without a deadline waits for a completely
	// natural drain and never aborts a dispatch.
	forceCtx, cancelForce := reserveDeadline(ctx, forcedDispatchGracePeriod)
	defer cancelForce()
	forceDone := forceCtx.Done()
	for {
		select {
		case err := <-finalized:
			return err
		case <-forceDone:
			// Cancel dispatches and any active Fetch once, then allow the
			// remaining grace period for their cleanup.
			m.cancel()
			forceDone = nil
		case <-ctx.Done():
			// The finalizer retains ownership of work that outlives the deadline.
			return ctx.Err()
		}
	}
}

func (m *ConsumerManager) finalizeSubscriptions(subscriptions []*TriggerSubscription) error {
	var errs []error
	for _, sub := range subscriptions {
		if err := sub.finalize(); err != nil {
			errs = append(errs, err)
		}
	}

	m.mu.Lock()
	clear(m.subscriptions)
	m.mu.Unlock()
	return errors.Join(errs...)
}

// GetSubscriptionCount returns the number of active subscriptions
func (m *ConsumerManager) GetSubscriptionCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.subscriptions)
}

// HasSubscription checks if a subscription exists for a trigger
func (m *ConsumerManager) HasSubscription(triggerUID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.subscriptions[triggerUID]
	return ok
}
