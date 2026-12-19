package modelclient

import (
	"context"
	"testing"

	kubeaiv1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Two Models share a name. LookupModel prefers the operator namespace, but a
// request that was resolved to the other namespace must scale that Model.
func TestScaleAtLeastOneReplica_ScalesModelInRequestNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, kubeaiv1.AddToScheme(scheme))

	var scaled []string
	c := NewModelClient(fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(model(operatorNS, "shared"), model("team-b", "shared")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(_ context.Context, _ client.Client, subResource string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
				require.Equal(t, "scale", subResource)
				scaled = append(scaled, obj.GetNamespace()+"/"+obj.GetName())
				return nil
			},
		}).Build(), operatorNS)

	require.NoError(t, c.ScaleAtLeastOneReplica(context.Background(), "team-b", "shared"))
	require.Equal(t, []string{"team-b/shared"}, scaled)
}

func TestScaleAtLeastOneReplica_NotFound(t *testing.T) {
	c := newTestClient(t, model("team-a", "shared"))
	err := c.ScaleAtLeastOneReplica(context.Background(), "team-b", "shared")
	require.ErrorContains(t, err, `model "shared" not found`)
}
