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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	brokerutils "knative.dev/eventing-natss/pkg/broker/utils"
	eventingduckv1 "knative.dev/eventing/pkg/apis/duck/v1"
	"knative.dev/eventing/pkg/kncloudevents"
)

// A permanent subscriber failure goes straight to the dead letter sink.
// Only the sink should be retried, even when subscriber retries remain.
func TestNonRetriableResponseSendsToDeadLetterSinkImmediately(t *testing.T) {
	for _, tc := range []struct {
		name       string
		retry      *int32
		sinkStatus int
		wantCalls  int
	}{
		{"accepted", int32Ptr(2), http.StatusAccepted, 1},
		{"permanent rejection", int32Ptr(2), http.StatusBadRequest, 1},
		{"retryable failure", int32Ptr(2), http.StatusServiceUnavailable, 3},
		{"four retries with exponential backoff", int32Ptr(4), http.StatusServiceUnavailable, 5},
		{"zero retries", int32Ptr(0), http.StatusServiceUnavailable, 1},
		{"unset retries", nil, http.StatusServiceUnavailable, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var subscriberCalls atomic.Int64
			subscriber := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				subscriberCalls.Add(1)
				w.WriteHeader(http.StatusBadRequest)
			}))
			t.Cleanup(subscriber.Close)

			var sinkCalls atomic.Int64
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sinkCalls.Add(1)
				w.WriteHeader(tc.sinkStatus)
			}))
			t.Cleanup(sink.Close)

			policy, delay := eventingduckv1.BackoffPolicyExponential, "PT1S"
			retry, err := kncloudevents.RetryConfigFromDeliverySpec(eventingduckv1.DeliverySpec{
				Retry: tc.retry, BackoffPolicy: &policy, BackoffDelay: &delay,
			})
			require.NoError(t, err)
			// Record the configured delays without making the test sleep.
			backoff := retry.Backoff
			delays := make(chan time.Duration, 10)
			retry.Backoff = func(attempt int, resp *http.Response) time.Duration {
				delays <- backoff(attempt, resp)
				return 0
			}
			const timeout = time.Second
			_, js, stream, consumer := subscribeTimeoutTest(t, subscriber.URL, "", sink.URL,
				&retry, timeout, brokerutils.ConsumerAckWait(timeout))
			publishStructuredCE(t, js, brokerutils.BrokerPublishSubjectName("default", "timeout-broker"), "non-retriable-event")
			waitTimeoutMessageSettled(t, js, stream, consumer)

			require.EqualValues(t, 1, subscriberCalls.Load())
			require.EqualValues(t, tc.wantCalls, sinkCalls.Load())
			require.Len(t, delays, tc.wantCalls-1)
			for i := range tc.wantCalls - 1 {
				require.Equal(t, time.Second<<i, <-delays)
			}
		})
	}
}
