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

package dispatcher

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/apimachinery/pkg/types"
	"knative.dev/eventing-natss/pkg/channel/jetstream/utils"
	"knative.dev/eventing/pkg/eventingtls"
	"knative.dev/eventing/pkg/kncloudevents"
	"knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	"knative.dev/pkg/logging"
	logtesting "knative.dev/pkg/logging/testing"

	dispatchertesting "knative.dev/eventing-natss/pkg/channel/jetstream/dispatcher/testing"
)

func TestPushConsumerLogsDeliveryOutcome(t *testing.T) {
	s := dispatchertesting.RunBasicJetstreamServer()
	defer dispatchertesting.ShutdownJSServerAndRemoveStorage(t, s)
	conn, js := dispatchertesting.JsClient(t, s)
	defer conn.Close()

	const (
		failureLog = "push dispatch failed"
		successLog = "push dispatch completed"
	)
	for _, tc := range []struct {
		name     string
		status   int
		withSink bool
		wantLog  string
	}{
		{"failed", http.StatusBadRequest, false, failureLog},
		{"accepted", http.StatusAccepted, false, successLog},
		{"dead letter accepted", http.StatusBadRequest, true, successLog},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const stream = "PUSH"
			const subject = "push.events"
			_, err := js.AddStream(&nats.StreamConfig{Name: stream, Subjects: []string{subject}, Storage: nats.MemoryStorage})
			require.NoError(t, err)
			defer js.DeleteStream(stream) //nolint:errcheck
			subscriber := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer subscriber.Close()
			subscriberURL, err := apis.ParseURL(subscriber.URL)
			require.NoError(t, err)

			sub := Subscription{UID: "worker"}
			sub.Subscriber.URL = subscriberURL
			if tc.withSink {
				sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusAccepted)
				}))
				defer sink.Close()
				sinkURL, err := apis.ParseURL(sink.URL)
				require.NoError(t, err)
				sub.DeadLetter = &duckv1.Addressable{URL: sinkURL}
			}
			outcomes := make(chan string, 2)
			logger := logtesting.TestLogger(t).WithOptions(zap.Hooks(func(entry zapcore.Entry) error {
				switch entry.Message {
				case failureLog, successLog:
					outcomes <- entry.Message
				}
				return nil
			}))
			d := &Dispatcher{js: js, dispatcher: kncloudevents.NewDispatcher(eventingtls.ClientConfig{}, nil),
				consumerNameFunc: utils.ConsumerName, consumerSubjectFunc: func(string, string, string) string { return "push.deliver" }, consumers: make(map[types.UID]Consumer)}
			_, err = d.subscribe(logging.WithLogger(t.Context(), logger), ChannelConfig{StreamName: stream}, sub, true)
			require.NoError(t, err)
			defer d.consumers[sub.UID].Close() //nolint:errcheck
			_, err = js.Publish(subject, []byte(`{"specversion":"1.0","id":"1","source":"/test","type":"test"}`))
			require.NoError(t, err)
			select {
			case got := <-outcomes:
				require.Equal(t, tc.wantLog, got)
			case <-time.After(3 * time.Second):
				t.Fatal("no push dispatch outcome")
			}
			select {
			case got := <-outcomes:
				t.Fatalf("unexpected second outcome: %s", got)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}
