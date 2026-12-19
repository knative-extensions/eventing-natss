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

package utils

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"knative.dev/eventing/pkg/kncloudevents"
)

type deliveryContextKey struct{}

type deliveryContext struct {
	lifecycle     context.Context
	ackWait       time.Duration
	renewalWindow func(context.Context) time.Duration
}

// WithDeadLetterCancel allows unsubscribing a push consumer to stop sink
// retries without interrupting subscriber or reply requests in progress.
func WithDeadLetterCancel(ctx context.Context) (context.Context, context.CancelCauseFunc) {
	lifetime, cancel := context.WithCancelCause(ctx)
	return context.WithValue(ctx, deliveryContextKey{}, deliveryContext{lifecycle: lifetime}), cancel
}

// WithDeliveryContext preserves the consumer lifetime and AckWait before a
// subscriber request gets its own deadline. Repeated calls retain that parent.
func WithDeliveryContext(ctx context.Context, ackWait time.Duration, renewalWindow func(context.Context) time.Duration) context.Context {
	delivery, ok := ctx.Value(deliveryContextKey{}).(deliveryContext)
	if !ok {
		delivery.lifecycle = ctx
	} else if delivery.ackWait > 0 {
		return ctx
	}
	delivery.ackWait = ackWait
	delivery.renewalWindow = renewalWindow
	return context.WithValue(ctx, deliveryContextKey{}, delivery)
}

// DeadLetterRetryConfig gives the dead letter sink an independent retry budget
// without changing the shared subscriber configuration.
func DeadLetterRetryConfig(config *kncloudevents.RetryConfig, subscriberTimeout time.Duration) kncloudevents.RetryConfig {
	result := kncloudevents.NoRetries()
	if config != nil {
		result = *config
	}
	result.CheckRetry = kncloudevents.SelectiveRetry
	if result.Backoff == nil {
		result.Backoff = kncloudevents.NoRetries().Backoff
	}
	if result.RequestTimeout <= 0 {
		result.RequestTimeout = subscriberTimeout
		if result.RequestTimeout <= 0 {
			result.RequestTimeout = defaultRequestTimeout
		}
	}
	return result
}

// StartDelivery keeps a message pending across subscriber and sink requests.
// Its context retains tracing independently of the subscriber's AckWait guard.
// Consumer shutdown allows one AckWait for in-flight work to finish; an explicit
// consumer close or a caller deadline stops it immediately. stop must run before the handler exits.
func StartDelivery(ctx context.Context, msg *nats.Msg) (context.Context, func(), error) {
	delivery, ok := ctx.Value(deliveryContextKey{}).(deliveryContext)
	if !ok {
		delivery = deliveryContext{lifecycle: ctx, ackWait: defaultRequestTimeout}
	}
	if err := context.Cause(delivery.lifecycle); err != nil {
		return nil, nil, err
	}
	if delivery.ackWait <= 0 {
		delivery.ackWait = defaultRequestTimeout
	}

	dlsCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	// Do not gate the subscriber request on an extra NATS round trip.
	// Slow requests renew periodically. The sink confirms progress before
	// its first attempt, even if the subscriber returned immediately.
	// Observe cancellation independently of a blocked progress confirmation.
	stopWatching := context.AfterFunc(delivery.lifecycle, func() {
		cause := context.Cause(delivery.lifecycle)
		if cause == context.Canceled {
			select {
			case <-dlsCtx.Done():
				return
			case <-time.After(delivery.ackWait):
			}
		}
		cancel(cause)
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		window := delivery.ackWait
		if delivery.renewalWindow != nil {
			// Keep the lookup off the HTTP path and leave room for progress.
			lookup, finish := context.WithTimeout(dlsCtx, min(window/3, 100*time.Millisecond))
			window = min(window, delivery.renewalWindow(lookup))
			finish()
		}
		confirmationWindow := max(window/3, time.Nanosecond)
		interval := min(confirmationWindow, AckWaitMargin/2)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-dlsCtx.Done():
				return
			case <-ticker.C:
				if err := ConfirmAck(dlsCtx, confirmationWindow, msg.InProgress); err != nil {
					cancel(fmt.Errorf("extend AckWait during dead letter delivery: %w", err))
					return
				}
			}
		}
	}()
	return dlsCtx, func() {
		stopWatching()
		cancel(nil)
		<-done
	}, nil
}

// ConfirmAck retries transient NATS errors, including a short gap in responders
// during leader election. All attempts share the same acknowledgement window.
func ConfirmAck(ctx context.Context, window time.Duration, ack func(...nats.AckOpt) error) error {
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	for {
		attempt, stop := context.WithTimeout(ctx, window/2)
		err := ack(nats.Context(attempt))
		stop()
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if !errors.Is(err, nats.ErrNoResponders) && !errors.Is(err, nats.ErrConnectionReconnecting) &&
			!errors.Is(err, nats.ErrDisconnected) && !errors.Is(err, nats.ErrTimeout) && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(min(window/8, 100*time.Millisecond)):
		}
	}
}
