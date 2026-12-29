package modelcontroller

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReconcileAdaptersAfterServerRestart(t *testing.T) {
	const oldID, newID = "containerd://a", "containerd://b"
	adapters := []v1.Adapter{
		{Name: "sql", URL: "hf://org/sql"},
		{Name: "chat", URL: "hf://org/chat"},
	}
	// Not in the Model anymore, but not unloaded yet.
	obsolete := v1.Adapter{Name: "old", URL: "hf://org/old"}

	cases := map[string]struct {
		restarted bool
		// noStoredID simulates adapters that were loaded before KubeAI stored the container ID.
		noStoredID  bool
		expAdapters int
	}{
		"no restart":                {expAdapters: 2},
		"restart":                   {restarted: true, expAdapters: 0},
		"no stored ID, no restart":  {noStoredID: true, expAdapters: 2},
		"no stored ID, one restart": {noStoredID: true, restarted: true, expAdapters: 0},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "model-llama-0",
					Namespace: metav1.NamespaceDefault,
					Labels:    map[string]string{appKubernetesIOName: strings.ToLower(v1.VLLMEngine)},
				},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
					{Name: serverContainerName, ContainerID: oldID},
					// Reconciling stops before it runs a command in the loader container.
					{Name: loaderContainerName, Ready: false},
				}},
			}
			r := &ModelReconciler{
				Client: fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(pod).WithStatusSubresource(pod).Build(),
			}
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			for _, adapter := range append([]v1.Adapter{obsolete}, adapters...) {
				require.NoError(t, r.updatePodAdapterLoaded(ctx, pod, adapter))
			}
			if c.noStoredID {
				delete(pod.Annotations, v1.PodAdaptersContainerIDAnnotation)
				require.NoError(t, r.Update(ctx, pod))
			}
			if c.restarted {
				pod.Status.ContainerStatuses[0].ContainerID = newID
				pod.Status.ContainerStatuses[0].RestartCount = 1
				require.NoError(t, r.Status().Update(ctx, pod))
			}

			reconcile := func() {
				err := r.reconcileAdapters(ctx, []*corev1.Pod{pod}, adapters)
				require.ErrorIs(t, err, errReturnEarly)
				require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			}
			reconcile()
			labelled := getLabelledAdapters(pod)
			require.Contains(t, labelled, obsolete.Name, "still has to be unloaded")
			require.Len(t, labelled, c.expAdapters+1)
			require.Contains(t, pod.Labels, appKubernetesIOName, "other labels are kept")

			// Adapters that were loaded into the current container stay.
			for _, adapter := range adapters {
				require.NoError(t, r.updatePodAdapterLoaded(ctx, pod, adapter))
			}
			reconcile()
			require.Len(t, getLabelledAdapters(pod), len(adapters)+1)
		})
	}
}
