/*
Copyright 2020 The Knative Authors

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

package dispatcher

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/trace"

	"go.uber.org/zap"
	"knative.dev/eventing/pkg/broker"
	"knative.dev/eventing/pkg/kncloudevents"
	"knative.dev/eventing/pkg/kncloudevents/attributes"
	"knative.dev/pkg/apis"
	"knative.dev/pkg/logging"
	"knative.dev/pkg/network"
	"knative.dev/pkg/system"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/cloudevents/sdk-go/v2/binding"
	"k8s.io/apimachinery/pkg/types"
	jsutils "knative.dev/eventing-natss/pkg/channel/jetstream/utils"

	eventingapis "knative.dev/eventing/pkg/apis"
	"knative.dev/eventing/pkg/utils"
	duckv1 "knative.dev/pkg/apis/duck/v1"

	_ "unsafe"
)

//go:linkname getClientForAddressable knative.dev/eventing/pkg/kncloudevents.getClientForAddressable
func getClientForAddressable(addressable duckv1.Addressable) (*http.Client, error)

//go:linkname sanitizeAddressable knative.dev/eventing/pkg/kncloudevents.sanitizeAddressable
func sanitizeAddressable(addressable *duckv1.Addressable) *duckv1.Addressable

//go:linkname executeRequest knative.dev/eventing/pkg/kncloudevents.(*Dispatcher).executeRequest
func executeRequest(d *kncloudevents.Dispatcher, ctx context.Context, target duckv1.Addressable, message cloudevents.Message, additionalHeaders http.Header, retryConfig *kncloudevents.RetryConfig, oidcServiceAccount *types.NamespacedName, transformers ...binding.Transformer) (context.Context, cloudevents.Message, *kncloudevents.DispatchInfo, error)

type SendOption func(*senderConfig) error

func WithReply(reply *duckv1.Addressable) SendOption {
	return func(sc *senderConfig) error {
		sc.reply = reply

		return nil
	}
}

func WithDeadLetterSink(dls *duckv1.Addressable) SendOption {
	return func(sc *senderConfig) error {
		sc.deadLetterSink = dls

		return nil
	}
}

func WithRetryConfig(retryConfig *kncloudevents.RetryConfig) SendOption {
	return func(sc *senderConfig) error {
		sc.retryConfig = retryConfig

		return nil
	}
}

func WithHeader(header http.Header) SendOption {
	return func(sc *senderConfig) error {
		sc.additionalHeaders = header

		return nil
	}
}

func WithTransformers(transformers ...binding.Transformer) SendOption {
	return func(sc *senderConfig) error {
		sc.transformers = transformers

		return nil
	}
}

type senderConfig struct {
	reply              *duckv1.Addressable
	deadLetterSink     *duckv1.Addressable
	additionalHeaders  http.Header
	retryConfig        *kncloudevents.RetryConfig
	transformers       binding.Transformers
	oidcServiceAccount *types.NamespacedName
}

func SendMessage(dispatcher *kncloudevents.Dispatcher, ctx context.Context, message binding.Message, destination duckv1.Addressable, ackWait time.Duration, msg *nats.Msg, options ...SendOption) (*kncloudevents.DispatchInfo, error) {
	config := &senderConfig{
		additionalHeaders: make(http.Header),
	}

	// apply options
	for _, opt := range options {
		if err := opt(config); err != nil {
			return nil, fmt.Errorf("could not apply option: %w", err)
		}
	}

	ctx = jsutils.WithDeliveryContext(ctx, ackWait, nil)
	return send(dispatcher, ctx, message, destination, ackWait, msg, config)
}

func send(dispatcher *kncloudevents.Dispatcher, ctx context.Context, message binding.Message, destination duckv1.Addressable, ackWait time.Duration, msg *nats.Msg, config *senderConfig) (*kncloudevents.DispatchInfo, error) {
	logger := logging.FromContext(ctx)
	dispatchExecutionInfo := &kncloudevents.DispatchInfo{}

	// All messages that should be finished at the end of this function
	// are placed in this slice
	messagesToFinish := []binding.Message{message}
	defer func() {
		for _, msg := range messagesToFinish {
			_ = msg.Finish(nil)
		}
	}()

	// A reply-only Subscription delivers the original event to the reply
	// endpoint. Its absence of a subscriber is not a delivery failure.
	if destination.URL == nil && config.reply != nil && config.reply.URL != nil {
		destination = *config.reply
		config.reply = nil
	}
	if destination.URL == nil && config.deadLetterSink == nil {
		return dispatchExecutionInfo, fmt.Errorf("can not dispatch message to nil destination.URL")
	}

	// sanitize eventual host-only URLs
	destination = *sanitizeAddressable(&destination)
	config.reply = sanitizeAddressable(config.reply)
	config.deadLetterSink = sanitizeAddressable(config.deadLetterSink)

	subscriberConfig := kncloudevents.NoRetries()

	retryNumber, err := numDelivered(msg)
	if err != nil {
		retryNumber = 1
		logger.Errorw("failed to get nats message metadata, assuming it is 1", zap.Error(err))
	}

	maxRetries := 0
	if config.retryConfig != nil {
		maxRetries = config.retryConfig.RetryMax
	}
	lastTry := retryNumber > maxRetries

	// Add `Prefer: reply` header no matter if a reply destination is provided. Discussion: https://github.com/knative/eventing/pull/5764
	additionalHeadersForDestination := http.Header{}
	if config.additionalHeaders != nil {
		additionalHeadersForDestination = config.additionalHeaders.Clone()
	}
	additionalHeadersForDestination.Set("Prefer", "reply")

	subscriberConfig.RequestTimeout = jsutils.CalcRequestTimeout(retryNumber, ackWait)
	// A slow final subscriber request can use the entire acknowledgement
	// window. Keep the same heartbeat running across the handoff to the sink.
	var dlsCtx context.Context
	var startErr error
	var stop func()
	if config.deadLetterSink != nil {
		// Draining push subscriptions can still have queued subscriber
		// requests after sink retries have been explicitly canceled.
		dlsCtx, stop, startErr = jsutils.StartDelivery(ctx, msg)
	}
	var responseMessage binding.Message
	recovering := config.deadLetterSink != nil && retryNumber-1 > maxRetries
	if destination.URL == nil {
		// There is no endpoint to retry. Route the original event to the sink
		// even when the consumer has unlimited redeliveries.
		destination.URL = &apis.URL{}
		err = errors.New("missing subscriber URL")
		dispatchExecutionInfo.ResponseCode = kncloudevents.NoResponse
		dispatchExecutionInfo.ResponseBody = []byte(err.Error())
	} else if recovering {
		// JetStream retains the event, but not the previous HTTP response.
		// Never repeat an exhausted subscriber request during recovery.
		err = errors.New("JetStream delivery limit reached without an acknowledgement")
		dispatchExecutionInfo.ResponseCode = kncloudevents.NoResponse
		dispatchExecutionInfo.ResponseBody = []byte(err.Error())
	} else {
		ctx, responseMessage, dispatchExecutionInfo, err = executeRequest(dispatcher, ctx, destination, message, additionalHeadersForDestination, &subscriberConfig, config.oidcServiceAccount, config.transformers)
	}
	retriable := err != nil && jsutils.IsRetriableStatusCode(dispatchExecutionInfo.ResponseCode)

	// Finish the dead letter retries before settling the original message.
	if err != nil && (lastTry || !retriable) && config.deadLetterSink != nil {
		logger.Errorw("subscriber delivery failed, forwarding to dead letter sink", zap.Error(err), zap.Int("dispatch_resp_code", dispatchExecutionInfo.ResponseCode))
		if startErr != nil {
			return dispatchExecutionInfo, fmt.Errorf("unable to start dead letter delivery: %w", startErr)
		}
		if err := jsutils.ConfirmAck(dlsCtx, ackWait/3, msg.InProgress); err != nil {
			stop()
			return dispatchExecutionInfo, fmt.Errorf("confirm progress before dead letter delivery: %w", err)
		}
		dlsCtx = trace.ContextWithSpan(dlsCtx, trace.SpanFromContext(ctx))
		deadLetterInfo, deadLetterErr := config.sendToDeadLetterSink(dlsCtx, dispatcher, message, destination.URL, dispatchExecutionInfo, subscriberConfig.RequestTimeout)
		cause := context.Cause(dlsCtx)
		stop()
		if deadLetterErr != nil && cause != nil {
			return deadLetterInfo, fmt.Errorf("dead letter delivery interrupted: %w", cause)
		}

		// The sink can accept the event just as shutdown cancels the request.
		// Stop progress updates before the final acknowledgement and bound
		// the wait for its reply independently of the HTTP request.
		settleErr := settleDelivery(ctx, msg, ackWait, !retriable)
		if settleErr != nil {
			settleErr = fmt.Errorf("settle message after dead letter delivery: %w", settleErr)
		}
		if deadLetterErr != nil {
			return deadLetterInfo, errors.Join(fmt.Errorf("unable to complete request to either %s (%v) or %s (%w)", destination.URL, err, config.deadLetterSink.URL, deadLetterErr), settleErr)
		}
		return deadLetterInfo, settleErr
	}

	if stop != nil {
		stop()
	}
	if err != nil {
		// A rejected consumer update can leave MaxDeliver unlimited after
		// the dead letter sink is removed. Honor the local retry limit.
		retrySubscriber := retriable && (config.retryConfig == nil || !lastTry)
		processDispatchFailure(ctx, msg, config.retryConfig, retryNumber, dispatchExecutionInfo, retrySubscriber, err)
		reason := "going for retry"
		if !retriable {
			reason = "response is not retriable"
		} else if !retrySubscriber {
			reason = "last try failed"
		}
		return dispatchExecutionInfo, fmt.Errorf("unable to complete request to %s: %w, %s", destination.URL, err, reason)
	}

	ackErr := settleDelivery(ctx, msg, ackWait, false)
	if ackErr != nil {
		logger.Errorw("failed to acknowledge subscriber delivery", zap.Error(ackErr))
		ackErr = fmt.Errorf("acknowledge successful subscriber delivery: %w", ackErr)
	}

	responseAdditionalHeaders := utils.PassThroughHeaders(dispatchExecutionInfo.ResponseHeader)

	if config.additionalHeaders.Get(eventingapis.KnNamespaceHeader) != "" {
		if responseAdditionalHeaders == nil {
			responseAdditionalHeaders = make(http.Header)
		}
		responseAdditionalHeaders.Set(eventingapis.KnNamespaceHeader, config.additionalHeaders.Get(eventingapis.KnNamespaceHeader))
	}

	if responseMessage == nil {
		// No response, dispatch completed
		return dispatchExecutionInfo, ackErr
	}

	messagesToFinish = append(messagesToFinish, responseMessage)

	if config.reply == nil {
		return dispatchExecutionInfo, ackErr
	}

	// send reply

	ctx, responseResponseMessage, dispatchExecutionInfo, err := executeRequest(dispatcher, ctx, *config.reply, responseMessage, responseAdditionalHeaders, config.retryConfig, config.oidcServiceAccount, config.transformers)
	if err != nil {
		// If DeadLetter is configured, then send original message with knative error extensions
		if config.deadLetterSink != nil {
			dispatchTransformers := deadLetterErrorTransformers(config.reply.URL, dispatchExecutionInfo)
			_, deadLetterResponse, dispatchExecutionInfo, deadLetterErr := executeRequest(dispatcher, ctx, *config.deadLetterSink, message, responseAdditionalHeaders, config.retryConfig, config.oidcServiceAccount, append(config.transformers, dispatchTransformers))
			if deadLetterErr != nil {
				return dispatchExecutionInfo, fmt.Errorf("failed to forward reply to %s (%v) and failed to send it to the dead letter sink %s (%v)", config.reply.URL, err, config.deadLetterSink.URL, deadLetterErr)
			}
			if deadLetterResponse != nil {
				messagesToFinish = append(messagesToFinish, deadLetterResponse)
			}

			return dispatchExecutionInfo, ackErr
		}
		// No DeadLetter, just fail
		return dispatchExecutionInfo, fmt.Errorf("failed to forward reply to %s: %w", config.reply.URL, err)
	}
	if responseResponseMessage != nil {
		messagesToFinish = append(messagesToFinish, responseResponseMessage)
	}

	return dispatchExecutionInfo, ackErr
}

func deadLetterErrorTransformers(destination *apis.URL, failure *kncloudevents.DispatchInfo) binding.Transformers {
	if destination == nil {
		destination = &apis.URL{}
	}
	body := failure.ResponseBody
	// The broker filter wraps the actual subscriber's destination and response.
	// A recovered JetStream delivery has no HTTP response to unwrap.
	if failure.ResponseCode != kncloudevents.NoResponse && destination.Host == network.GetServiceHostname("broker-filter", system.Namespace()) {
		var info broker.ErrExtensionInfo
		if err := json.Unmarshal(body, &info); err != nil || info.ErrDestination == nil {
			return nil
		}
		destination = sanitizeAddressable(&duckv1.Addressable{URL: info.ErrDestination}).URL
		body = info.ErrResponseBody
	}

	// Bound the input before encoding so the complete result fits the extension.
	limit := base64.StdEncoding.DecodedLen(attributes.KnativeErrorDataExtensionMaxLength)
	data := base64.StdEncoding.EncodeToString(body[:min(len(body), limit)])
	return attributes.KnativeErrorTransformers(*destination.URL(), failure.ResponseCode, data)
}

func (config *senderConfig) sendToDeadLetterSink(ctx context.Context, dispatcher *kncloudevents.Dispatcher, message binding.Message, destination *apis.URL, failure *kncloudevents.DispatchInfo, timeout time.Duration) (*kncloudevents.DispatchInfo, error) {
	retry := jsutils.DeadLetterRetryConfig(config.retryConfig, timeout)
	transformers := append(config.transformers, deadLetterErrorTransformers(destination, failure))
	send := func() (*kncloudevents.DispatchInfo, error) {
		_, response, info, err := executeRequest(dispatcher, ctx, *config.deadLetterSink, message, config.additionalHeaders, &retry, config.oidcServiceAccount, transformers)
		if response != nil {
			_ = response.Finish(nil)
		}
		return info, err
	}

	info, err := send()
	if err == nil || info.ResponseCode != kncloudevents.NoResponse || ctx.Err() != nil {
		return info, err
	}
	// Request setup failed before the first HTTP attempt. Retry setup once
	// without sending the event back to the subscriber.
	select {
	case <-time.After(retry.Backoff(0, nil)):
		return send()
	case <-ctx.Done():
		return info, err
	}
}

// An accepted HTTP request still needs acknowledgement if the request context
// expires while the response is being read.
func settleDelivery(ctx context.Context, msg *nats.Msg, ackWait time.Duration, terminate bool) error {
	ack := msg.Ack
	if terminate {
		ack = msg.Term
	}
	return jsutils.ConfirmAck(context.WithoutCancel(ctx), ackWait, ack)
}

func numDelivered(msg *nats.Msg) (int, error) {
	meta, err := msg.Metadata()
	if err != nil {
		return 0, err
	}
	return int(meta.NumDelivered), nil
}

func processDispatchFailure(ctx context.Context, msg *nats.Msg, retryConfig *kncloudevents.RetryConfig, retryNumber int, dispatchExecutionInfo *kncloudevents.DispatchInfo, retrySubscriber bool, err error) {
	logger := logging.FromContext(ctx)
	logger.Error("failed to execute message", zap.Error(err), zap.Any("dispatch_resp_code", dispatchExecutionInfo.ResponseCode))

	if retrySubscriber {
		response := &http.Response{
			StatusCode: dispatchExecutionInfo.ResponseCode,
			Header:     dispatchExecutionInfo.ResponseHeader,
		}
		if err := msg.NakWithDelay(jsutils.CalculateNakDelayForRetryNumber(retryNumber, retryConfig, response), nats.Context(ctx)); err != nil {
			logger.Error("failed to Nack message after failed delivery to subscriber", zap.Error(err))
		}
	} else if err := msg.Term(nats.Context(ctx)); err != nil {
		logger.Error("failed to Term message after failed delivery to subscriber", zap.Error(err))
	}
}
