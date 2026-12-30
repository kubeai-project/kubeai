package apiutils

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	v1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/stretchr/testify/require"
)

func TestParseRequest(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		path       string
		headers    http.Header
		expModel   string
		expAdapter string
		expPrefix  string
	}{
		{
			name:     "model only",
			body:     `{"model": "test-model"}`,
			path:     "/v1/chat/completions",
			expModel: "test-model",
		},
		{
			name:       "model and adapter",
			body:       `{"model": "test-model_test-adapter"}`,
			path:       "/v1/chat/completions",
			expModel:   "test-model",
			expAdapter: "test-adapter",
		},
		{
			name:     "openai chat completion missing messages",
			body:     `{"model": "test-model"}`,
			path:     "/v1/chat/completions",
			expModel: "test-model",
		},
		{
			name:     "openai chat completion missing user message",
			body:     `{"model": "test-model", "messages": [{"role": "system", "content": "test"}]}`,
			path:     "/v1/chat/completions",
			expModel: "test-model",
		},
		{
			name:      "openai chat completion",
			body:      `{"model": "test-model", "messages": [{"role": "user", "content": "test-prefix"}]}`,
			path:      "/v1/chat/completions",
			expModel:  "test-model",
			expPrefix: "test-prefi", // "test-prefix" (max 10) --> "test-prefi"
		},
		{
			name:      "openai legacy completion",
			body:      `{"model": "test-model", "prompt": "test-prefix"}`,
			path:      "/v1/completions",
			expModel:  "test-model",
			expPrefix: "test-prefi", // "test-prefix" (max 10) --> "test-prefi"
		},
		{
			name:     "rerank request",
			body:     `{"model": "test-model", "query": "q", "documents": ["d1", "d2"]}`,
			path:     "/v1/rerank",
			expModel: "test-model",
		},
		{
			name:     "classify request",
			body:     `{"model": "test-model", "input": ["t1", "t2"], "raw_scores": true}`,
			path:     "/v1/classify",
			expModel: "test-model",
		},
		{
			name:      "chat completion with tool schema",
			body:      `{"model": "test-model", "messages": [{"role": "user", "content": "test"}], "tools": [{"type": "function", "function": {"name": "get_weather", "description": "Get current weather", "parameters": {"type": "object", "properties": {"location": {"type": "string", "description": "City name"}, "unit": {"type": "string", "enum": ["celsius", "fahrenheit"]}}, "required": ["location"]}}}, {"type": "function", "function": {"name": "get_time", "description": "Get current time", "parameters": {"type": "object", "properties": {"timezone": {"type": "string", "description": "IANA tz"}, "format": {"type": "string", "enum": ["12h", "24h"]}}, "required": ["timezone"]}}}]}`,
			path:      "/v1/chat/completions",
			expModel:  "test-model",
			expPrefix: "test",
		},
		{
			name:     "realtime model query param",
			body:     "",
			path:     "/v1/realtime?model=test-model",
			expModel: "test-model",
		},
		{
			name:     "realtime trimmed model query param",
			body:     "",
			path:     "/v1/realtime?model=%20test-model%20",
			expModel: "test-model",
		},
		{
			name:       "realtime model and adapter query param",
			body:       "",
			path:       "/v1/realtime?model=test-model_test-adapter",
			expModel:   "test-model",
			expAdapter: "test-adapter",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()

			mockClient := &mockModelClient{prefixCharLen: 10}

			req, err := ParseRequest(ctx, mockClient, bytes.NewReader([]byte(c.body)), c.path, c.headers)
			require.NoError(t, err)

			require.Equal(t, c.expModel, req.Model, "model")
			require.Equal(t, c.expAdapter, req.Adapter, "adapter")
			require.Equal(t, c.expPrefix, req.Prefix, "prefix")

			if c.expAdapter == "" && !strings.HasPrefix(c.path, RealtimePath) {
				require.Equal(t, c.body, string(req.Body),
					"no-adapter path must forward the client body byte-for-byte")
			}
		})
	}

	t.Run("realtime missing model query param", func(t *testing.T) {
		_, err := ParseRequest(context.Background(), &mockModelClient{}, nil, RealtimePath, nil)
		require.ErrorIs(t, err, ErrBadRequest)
	})

	t.Run("realtime duplicate model query param", func(t *testing.T) {
		_, err := ParseRequest(context.Background(), &mockModelClient{}, nil, RealtimePath+"?model=a&model=b", nil)
		require.ErrorIs(t, err, ErrBadRequest)
	})

	t.Run("realtime identical duplicate model query param", func(t *testing.T) {
		_, err := ParseRequest(context.Background(), &mockModelClient{}, nil, RealtimePath+"?model=a&model=a", nil)
		require.ErrorIs(t, err, ErrBadRequest)
	})

}

type mockModelClient struct {
	prefixCharLen int
}

func (m *mockModelClient) LookupModel(ctx context.Context, model, adapter string, selectors []string) (*v1.Model, error) {
	return &v1.Model{
		Spec: v1.ModelSpec{
			LoadBalancing: v1.LoadBalancing{
				Strategy: v1.PrefixHashStrategy,
				PrefixHash: v1.PrefixHash{
					// "test-prefix" --> "test-prefi"
					PrefixCharLength: m.prefixCharLen,
				},
			},
		},
	}, nil
}
