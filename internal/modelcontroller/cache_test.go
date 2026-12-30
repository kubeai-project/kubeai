package modelcontroller

import (
	"testing"

	v1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/kubeai-project/kubeai/internal/config"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func Test_finalizeCache(t *testing.T) {
	const loadJob, evictJob = "load-cache-my-model", "evict-cache-my-model"

	cases := map[string]struct {
		pvcPhase     corev1.PersistentVolumeClaimPhase
		existingJobs []string
		wantErr      error
		wantJobs     []string
	}{
		"pending pvc releases model without evicting": {
			pvcPhase:     corev1.ClaimPending,
			existingJobs: []string{loadJob},
		},
		"pending pvc releases model with stuck evict job": {
			pvcPhase:     corev1.ClaimPending,
			existingJobs: []string{loadJob, evictJob},
		},
		"bound pvc waits for eviction": {
			pvcPhase: corev1.ClaimBound,
			wantErr:  errReturnEarly,
			wantJobs: []string{evictJob},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, v1.AddToScheme(scheme))

			model := &v1.Model{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "my-model",
					DeletionTimestamp: ptr.To(metav1.Now()),
					Finalizers:        []string{v1.ModelCacheEvictionFinalizer},
				},
				Spec: v1.ModelSpec{CacheProfile: "my-cache"},
			}
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "shared-model-cache-my-cache"},
				Status:     corev1.PersistentVolumeClaimStatus{Phase: c.pvcPhase},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, pvc).Build()
			for _, name := range c.existingJobs {
				require.NoError(t, cl.Create(t.Context(), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name}}))
				require.NoError(t, cl.Create(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
					Name:   name,
					Labels: map[string]string{batchv1.JobNameLabel: name},
				}}))
			}

			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(model), model))
			r := &ModelReconciler{Client: cl, Scheme: scheme}
			err := r.finalizeCache(t.Context(), model, ModelConfig{
				CacheProfile: config.CacheProfile{SharedFilesystem: &config.CacheSharedFilesystem{}},
			})
			require.ErrorIs(t, err, c.wantErr)

			// The fake client removes the Model once its last finalizer is removed.
			models := &v1.ModelList{}
			require.NoError(t, cl.List(t.Context(), models))
			require.Equal(t, c.wantErr == nil, len(models.Items) == 0, "Model should only be released when finalized")

			jobs := &batchv1.JobList{}
			require.NoError(t, cl.List(t.Context(), jobs))
			gotJobs := make([]string, 0, len(jobs.Items))
			for _, job := range jobs.Items {
				gotJobs = append(gotJobs, job.Name)
			}
			require.ElementsMatch(t, c.wantJobs, gotJobs)

			pods := &corev1.PodList{}
			require.NoError(t, cl.List(t.Context(), pods))
			require.Empty(t, pods.Items, "Job Pods should be deleted")
		})
	}
}
