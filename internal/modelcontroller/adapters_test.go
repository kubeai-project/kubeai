package modelcontroller

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/kubeai-project/kubeai/internal/k8sutils"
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
	// Not in the Model anymore, but its files were not deleted yet.
	obsolete := v1.Adapter{Name: "old", URL: "hf://org/old"}

	cases := map[string]struct {
		restarted bool
		// noStoredID simulates adapters that were loaded before KubeAI stored the container ID.
		noStoredID bool
		expLoaded  bool
	}{
		"no restart":                {expLoaded: true},
		"restart":                   {restarted: true, expLoaded: false},
		"no stored ID, no restart":  {noStoredID: true, expLoaded: true},
		"no stored ID, one restart": {noStoredID: true, restarted: true, expLoaded: false},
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

			requireLoaded := func(adapters []v1.Adapter, expLoaded bool) {
				t.Helper()
				for _, adapter := range adapters {
					expValue := ""
					if expLoaded {
						expValue = k8sutils.StringHash(adapter.URL)
					}
					require.Equal(t, expValue, k8sutils.GetLabel(pod, v1.PodAdapterLabel(adapter.Name)), adapter.Name)
				}
				require.Contains(t, pod.Labels, v1.PodAdapterLabel(obsolete.Name), "files still have to be deleted")
			}
			reconcile := func() {
				t.Helper()
				require.ErrorIs(t, r.reconcileAdapters(ctx, []*corev1.Pod{pod}, adapters), errReturnEarly)
				require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			}

			reconcile()
			requireLoaded(append([]v1.Adapter{obsolete}, adapters...), c.expLoaded)

			// The adapters of the Model are loaded into the current container.
			for _, adapter := range adapters {
				require.NoError(t, r.updatePodAdapterLoaded(ctx, pod, adapter))
			}
			reconcile()
			requireLoaded(adapters, true)
			// The other one was not, so it would be loaded if it was added to the Model again.
			requireLoaded([]v1.Adapter{obsolete}, c.expLoaded)
		})
	}
}
