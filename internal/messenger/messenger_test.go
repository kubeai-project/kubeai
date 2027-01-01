package messenger

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/kubeai-project/kubeai/internal/apiutils"
	"github.com/kubeai-project/kubeai/internal/metrics/metricstest"
	"github.com/stretchr/testify/require"
	"gocloud.dev/pubsub"
	"gocloud.dev/pubsub/mempubsub"
)

type fakeModelClient struct{}

func (fakeModelClient) LookupModel(context.Context, string, string, []string) (*v1.Model, error) {
	return &v1.Model{}, nil
}

func (fakeModelClient) ScaleAtLeastOneReplica(context.Context, string, string) error { return nil }

type fakeLoadBalancer struct{ addr string }

func (f fakeLoadBalancer) AwaitBestAddress(context.Context, *apiutils.Request) (string, func(), error) {
	return f.addr, func() {}, nil
}

func TestHandleRequest_BackendResponseBody(t *testing.T) {
	metricstest.Init(t)

	const stream = "data: {\"choices\":[{\"text\":\"hey\"}]}\n\ndata: [DONE]\n\n"

	cases := map[string]struct {
		backendCode int
		backendBody string
		want        string
	}{
		"json object": {
			backendCode: http.StatusOK,
			backendBody: `{"choices":[{"text":"hey"}]}`,
			want:        `{"metadata":{"my-id":"a"},"status_code":200,"body":{"choices":[{"text":"hey"}]}}`,
		},
		"plain text error": {
			backendCode: http.StatusInternalServerError,
			backendBody: "Internal Server Error",
			want:        `{"metadata":{"my-id":"a"},"status_code":500,"body":"Internal Server Error"}`,
		},
		"event stream": {
			backendCode: http.StatusOK,
			backendBody: stream,
			want:        `{"metadata":{"my-id":"a"},"status_code":200,"body":"data: {\"choices\":[{\"text\":\"hey\"}]}\n\ndata: [DONE]\n\n"}`,
		},
		"empty body": {
			backendCode: http.StatusServiceUnavailable,
			backendBody: "",
			want:        `{"metadata":{"my-id":"a"},"status_code":503,"body":""}`,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.backendCode)
				_, _ = io.WriteString(w, c.backendBody)
			}))
			defer backend.Close()

			requestsTopic := mempubsub.NewTopic()
			defer requestsTopic.Shutdown(ctx)
			requests := mempubsub.NewSubscription(requestsTopic, time.Minute)
			defer requests.Shutdown(ctx)
			responsesTopic := mempubsub.NewTopic()
			defer responsesTopic.Shutdown(ctx)
			responses := mempubsub.NewSubscription(responsesTopic, time.Minute)
			defer responses.Shutdown(ctx)

			m := &Messenger{
				modelClient:  fakeModelClient{},
				loadBalancer: fakeLoadBalancer{addr: strings.TrimPrefix(backend.URL, "http://")},
				HTTPC:        backend.Client(),
				requests:     requests,
				responses:    responsesTopic,
			}

			require.NoError(t, requestsTopic.Send(ctx, &pubsub.Message{
				Body: []byte(`{"metadata":{"my-id":"a"},"path":"/v1/completions","body":{"model":"test-model"}}`),
			}))
			req, err := requests.Receive(ctx)
			require.NoError(t, err)

			m.handleRequest(ctx, req)

			resp, err := responses.Receive(ctx)
			require.NoError(t, err)
			resp.Ack()
			require.JSONEq(t, c.want, string(resp.Body))
		})
	}
}

func TestParseMsgRequestRejectsRealtime(t *testing.T) {
	m := &Messenger{}
	for _, body := range []string{
		`{"path":"/v1/realtime"}`,
		`{"path":"/v1/realtime?model=decision"}`,
		`{"path":"v1/realtime?model=decision"}`,
	} {
		t.Run(body, func(t *testing.T) {
			_, err := m.parseMsgRequest(context.Background(), &pubsub.Message{Body: []byte(body)})
			if !errors.Is(err, apiutils.ErrBadRequest) {
				t.Fatalf("expected ErrBadRequest for %s, got %v", body, err)
			}
		})
	}
}
