package modelautoscaler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScrapeAndAggregateMetrics(t *testing.T) {
	// Two KubeAI replicas that are proxying requests for models and for adapters of these models.
	replicas := []string{
		`# TYPE kubeai_inference_requests_active gauge
kubeai_inference_requests_active{request_model="llama",request_type="http"} 2
kubeai_inference_requests_active{request_model="llama_sql",request_type="http"} 7
kubeai_inference_requests_active{request_model="llama_my_chat",request_type="http"} 1
kubeai_inference_requests_active{request_model="qwen",request_type="message"} 4
`,
		`# TYPE kubeai_inference_requests_active gauge
kubeai_inference_requests_active{request_model="llama_sql",request_type="http"} 3
`,
	}

	agg := newMetricsAggregation()
	for _, body := range replicas {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, body)
		}))
		defer srv.Close()
		require.NoError(t, scrapeAndAggregateMetrics(agg, srv.URL))
	}

	// The autoscaler looks up requests by the name of the Model.
	require.Len(t, agg.activeRequestsByModel, 2)
	require.ElementsMatch(t, []int64{2, 7, 1, 3}, agg.activeRequestsByModel["llama"])
	require.ElementsMatch(t, []int64{4}, agg.activeRequestsByModel["qwen"])
}
