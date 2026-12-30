package loadbalancer

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/kubeai-project/kubeai/internal/apiutils"
	"github.com/kubeai-project/kubeai/internal/metrics/metricstest"
	"github.com/kubeai-project/kubeai/internal/modelclient"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Models are namespaced, so two watched namespaces can each have a Model with
// the same name. The proxy resolves the name to one of them; requests must then
// be routed to that Model's Pods, regardless of the order in which the Pods of
// both Models were reconciled.
func TestRoutingWithSameModelNameInTwoNamespaces(t *testing.T) {
	const sharedName = "shared"
	for _, strategy := range []v1.LoadBalancingStrategy{v1.LeastLoadStrategy, v1.PrefixHashStrategy} {
		t.Run(string(strategy), func(t *testing.T) {
			metricstest.Init(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			lb := v1.LoadBalancing{Strategy: strategy, PrefixHash: v1.PrefixHash{Replication: 10, MeanLoadPercentage: 125, PrefixCharLength: 10}}
			modelA := &v1.Model{ObjectMeta: metav1.ObjectMeta{Name: sharedName, Namespace: "team-a"}, Spec: v1.ModelSpec{LoadBalancing: lb}}
			modelB := &v1.Model{ObjectMeta: metav1.ObjectMeta{Name: sharedName, Namespace: "team-b"}, Spec: v1.ModelSpec{LoadBalancing: lb}}
			podA := readyPodForRoutingTest("model-shared-a", "10.0.0.1")
			podA.Namespace, podA.Labels[v1.PodModelLabel] = "team-a", sharedName
			podB := readyPodForRoutingTest("model-shared-b", "10.0.0.2")
			podB.Namespace, podB.Labels[v1.PodModelLabel] = "team-b", sharedName

			c := routingTestClient(t, modelA, modelB, podA, podB)
			r := &LoadBalancer{Client: c, groups: map[string]*group{}}
			for _, p := range []client.Object{podA, podB} {
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)})
				require.NoError(t, err)
			}

			// The operator runs in "kubeai", so the name collision resolves
			// to the alphabetically first namespace: team-a.
			req, err := apiutils.ParseRequest(ctx, modelclient.NewModelClient(c, "kubeai"),
				strings.NewReader(`{"model":"shared","prompt":"hello world"}`), "/v1/completions", http.Header{})
			require.NoError(t, err)

			addr, done, err := r.AwaitBestAddress(ctx, req)
			require.NoError(t, err)
			done()
			require.Equal(t, "10.0.0.1:8000", addr, "request for team-a/shared was routed to a Pod of team-b/shared")
		})
	}
}
