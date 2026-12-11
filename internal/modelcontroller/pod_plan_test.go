package modelcontroller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	v1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/kubeai-project/kubeai/internal/config"
	"github.com/kubeai-project/kubeai/internal/k8sutils"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/rand"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testNewHash = "expected-hash"
)

var (
	testYoungTS = metav1.NewTime(time.Now())
	testOldTS   = metav1.NewTime(testYoungTS.Add(-time.Hour))
)

func Test_calculatePodPlan(t *testing.T) {
	r := &ModelReconciler{
		ModelRollouts: config.ModelRollouts{
			Surge: 1,
		},
	}

	model := &v1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-mdl",
			Namespace: "test-ns",
		},
		Spec: v1.ModelSpec{
			Engine:   v1.VLLMEngine,
			Replicas: ptr.To[int32](3),
			URL:      "hf://test-repo/test-model",
		},
	}

	src, err := r.parseModelSource(model.Spec.URL)
	require.NoError(t, err)
	modelConfig := ModelConfig{
		ResourceProfile: config.ResourceProfile{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
			NodeSelector: map[string]string{
				"node": "selector",
			},
		},
		Source: src,
	}

	expectedHash := k8sutils.PodHash(r.vLLMPodForModel(model, modelConfig).Spec)

	type readiness bool
	const ready = readiness(true)
	const unready = readiness(false)

	testPod := func(name string, hash string, rdy readiness) corev1.Pod {
		p := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
				Labels: map[string]string{
					v1.PodHashLabel: hash,
				},
			},
		}
		if rdy == ready {
			p.Status.Conditions = []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			}
		}
		return p
	}

	cases := []struct {
		name               string
		replicas           int32
		pods               []corev1.Pod
		observedTerminalAt map[string]time.Time
		wantNCreations     int
		wantDeletions      []string
		wantPrunes         []string
		wantRemain         []string
		jsonPatches        []config.JSONPatch
	}{
		{
			name: "do nothing",
			pods: []corev1.Pod{
				testPod("up-to-date-ready-1", expectedHash, ready),
				testPod("up-to-date-ready-2", expectedHash, ready),
				testPod("up-to-date-unready-3", expectedHash, unready),
			},
		},
		{
			name: "scale up",
			pods: []corev1.Pod{
				testPod("up-to-date-1", expectedHash, ready),
			},
			wantNCreations: 2,
		},
		{
			name: "scale down",
			pods: []corev1.Pod{
				testPod("ready-up-to-date-1", expectedHash, ready),
				testPod("ready-up-to-date-2", expectedHash, ready),
				testPod("unready-up-to-date", expectedHash, unready),
				testPod("ready-up-to-date-3", expectedHash, ready),
			},
			wantDeletions: []string{"unready-up-to-date"},
		},
		{
			name: "rollout add surge and delete unreadies",
			pods: []corev1.Pod{
				testPod("unready-out-of-date-1", "old-hash", unready),
				testPod("unready-out-of-date-2", "old-hash", unready),
				testPod("ready-out-of-date-3", "old-hash", ready),
			},
			wantNCreations: 1 + 2, // Expect surge Pod + 2 recreations.
			wantDeletions: []string{
				// Expect unready Pods to be deleted immediately even though all Pods are not ready.
				"unready-out-of-date-1", "unready-out-of-date-2",
			},
		},
		{
			name: "rollout wait for readiness before deleting last out of date pod",
			pods: []corev1.Pod{
				testPod("surge-pod", expectedHash, ready),
				testPod("unready-up-to-date-1", expectedHash, unready),
				testPod("unready-up-to-date-2", expectedHash, unready),
				testPod("ready-out-of-date-3", "old-hash", ready),
			},
		},
		{
			name: "rollout delete ready out of date pod",
			pods: []corev1.Pod{
				testPod("surge-pod", expectedHash, ready),
				testPod("unready-up-to-date-1", expectedHash, ready),
				testPod("unready-up-to-date-2", expectedHash, ready),
				testPod("ready-out-of-date-3", "old-hash", ready),
			},
			wantNCreations: 0,
			wantDeletions:  []string{"ready-out-of-date-3"},
		},
		{
			name: "terminating pods excluded from plan calculation",
			pods: []corev1.Pod{
				testPod("ready-new-1", expectedHash, ready),
				testPod("ready-new-2", expectedHash, ready),
				func() corev1.Pod {
					p := testPod("terminating-old", "old-hash", unready)
					now := metav1.Now()
					p.DeletionTimestamp = &now
					return p
				}(),
			},
			wantNCreations: 1,   // still needs 1 more pod to reach replicas=3
			wantDeletions:  nil, // terminating pod should NOT be re-deleted
		},
		{
			name:     "failed pod with matching hash triggers replacement without deleting failed pod",
			replicas: 1,
			pods: []corev1.Pod{
				func() corev1.Pod {
					p := testPod("failed-pod", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					return p
				}(),
			},
			wantNCreations: 1,
			wantDeletions:  nil,
			wantRemain:     []string{},
		},
		{
			name:     "succeeded pod with matching hash triggers replacement without deleting succeeded pod",
			replicas: 1,
			pods: []corev1.Pod{
				func() corev1.Pod {
					p := testPod("succeeded-pod", expectedHash, unready)
					p.Status.Phase = corev1.PodSucceeded
					return p
				}(),
			},
			wantNCreations: 1,
			wantDeletions:  nil,
			wantRemain:     []string{},
		},
		{
			name:     "pending replacement alongside retained failed pod creates nothing",
			replicas: 1,
			pods: []corev1.Pod{
				func() corev1.Pod {
					p := testPod("failed-pod", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					return p
				}(),
				func() corev1.Pod {
					p := testPod("pending-replacement", expectedHash, unready)
					p.Status.Phase = corev1.PodPending
					return p
				}(),
			},
			wantNCreations: 0,
			wantDeletions:  nil,
			wantRemain:     []string{"pending-replacement"},
		},
		{
			name:     "old-hash failed pod does not trigger rollout surge",
			replicas: 1,
			pods: []corev1.Pod{
				func() corev1.Pod {
					p := testPod("old-failed", "old-hash", unready)
					p.Status.Phase = corev1.PodFailed
					return p
				}(),
				testPod("ready-new", expectedHash, ready),
			},
			wantNCreations: 0,
			wantDeletions:  nil,
			wantRemain:     []string{"ready-new"},
		},
		{
			name:     "retains up to 3 terminal pods without pruning",
			replicas: 1,
			pods: []corev1.Pod{
				testPod("ready-1", expectedHash, ready),
				func() corev1.Pod {
					p := testPod("failed-1", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(1 * time.Minute))
					return p
				}(),
				func() corev1.Pod {
					p := testPod("failed-2", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(2 * time.Minute))
					return p
				}(),
				func() corev1.Pod {
					p := testPod("failed-3", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(3 * time.Minute))
					return p
				}(),
			},
			wantNCreations: 0,
			wantDeletions:  nil,
		},
		{
			name:     "prunes oldest terminal pods beyond retention cap of 3",
			replicas: 1,
			pods: []corev1.Pod{
				testPod("ready-1", expectedHash, ready),
				func() corev1.Pod {
					p := testPod("failed-newest", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(5 * time.Minute))
					return p
				}(),
				func() corev1.Pod {
					p := testPod("failed-oldest-1", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(1 * time.Minute))
					return p
				}(),
				func() corev1.Pod {
					p := testPod("succeeded-oldest-2", expectedHash, unready)
					p.Status.Phase = corev1.PodSucceeded
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(2 * time.Minute))
					return p
				}(),
				func() corev1.Pod {
					p := testPod("failed-3", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(3 * time.Minute))
					return p
				}(),
				func() corev1.Pod {
					p := testPod("failed-4", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(4 * time.Minute))
					return p
				}(),
				func() corev1.Pod {
					p := testPod("terminating-failed", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = testOldTS
					now := metav1.Now()
					p.DeletionTimestamp = &now
					return p
				}(),
			},
			wantNCreations: 0,
			wantDeletions:  nil,
			wantPrunes:     []string{"failed-oldest-1", "succeeded-oldest-2"},
		},
		{
			name:     "retains recently-failed long-running pod over older failures",
			replicas: 1,
			pods: []corev1.Pod{
				testPod("ready-1", expectedHash, ready),
				func() corev1.Pod {
					// Created long ago, but failed most recently on node reboot.
					p := testPod("long-running-just-failed", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(-30 * 24 * time.Hour))
					p.Status.ContainerStatuses = []corev1.ContainerStatus{
						{
							Name: serverContainerName,
							State: corev1.ContainerState{
								Terminated: &corev1.ContainerStateTerminated{
									FinishedAt: testYoungTS,
								},
							},
						},
					}
					return p
				}(),
				func() corev1.Pod {
					p := testPod("older-failure-1", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(-10 * 24 * time.Hour))
					p.Status.Conditions = []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(testOldTS.Add(-10 * 24 * time.Hour))},
					}
					return p
				}(),
				func() corev1.Pod {
					p := testPod("older-failure-2", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(-9 * 24 * time.Hour))
					return p
				}(),
				func() corev1.Pod {
					p := testPod("older-failure-3", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(-8 * 24 * time.Hour))
					return p
				}(),
			},
			wantNCreations: 0,
			wantDeletions:  nil,
			wantPrunes:     []string{"older-failure-1"},
		},
		{
			name:     "replaces missing active replica and prunes excess 4th failed pod",
			replicas: 1,
			pods: []corev1.Pod{
				func() corev1.Pod {
					p := testPod("failed-1", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(1 * time.Minute))
					return p
				}(),
				func() corev1.Pod {
					p := testPod("failed-2", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(2 * time.Minute))
					return p
				}(),
				func() corev1.Pod {
					p := testPod("failed-3", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(3 * time.Minute))
					return p
				}(),
				func() corev1.Pod {
					p := testPod("failed-4", expectedHash, unready)
					p.Status.Phase = corev1.PodFailed
					p.CreationTimestamp = metav1.NewTime(testOldTS.Add(4 * time.Minute))
					return p
				}(),
			},
			wantNCreations: 1,
			wantDeletions:  nil,
			wantPrunes:     []string{"failed-1"},
			wantRemain:     []string{},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r.ModelServerPods.JSONPatches = nil
			if c.jsonPatches != nil {
				r.ModelServerPods.JSONPatches = c.jsonPatches
			}
			testModel := model.DeepCopy()
			if c.replicas > 0 {
				testModel.Spec.Replicas = ptr.To(c.replicas)
			}
			plan, err := r.calculatePodPlan(&corev1.PodList{Items: c.pods}, testModel, modelConfig, c.observedTerminalAt)
			require.NoError(t, err)
			detailsCSV := strings.Join(plan.details, ", ")
			require.Lenf(t, plan.toCreate, c.wantNCreations, "Unexpected creation count, details: %v", detailsCSV)
			var deletionNames []string
			for _, p := range plan.toDelete {
				deletionNames = append(deletionNames, p.Name)
			}
			require.Lenf(t, deletionNames, len(c.wantDeletions), "Unexpected deletion count, details: %v", detailsCSV)
			require.Equalf(t, c.wantDeletions, deletionNames, "Unexpected deleteion names, details: %v", detailsCSV)
			var pruneNames []string
			for _, p := range plan.toPrune {
				pruneNames = append(pruneNames, p.Name)
			}
			require.Lenf(t, pruneNames, len(c.wantPrunes), "Unexpected prune count, details: %v", detailsCSV)
			require.Equalf(t, c.wantPrunes, pruneNames, "Unexpected prune names, details: %v", detailsCSV)
			if c.wantRemain != nil {
				remainNames := make([]string, 0, len(plan.toRemain))
				for _, p := range plan.toRemain {
					remainNames = append(remainNames, p.Name)
				}
				require.ElementsMatchf(t, c.wantRemain, remainNames, "Unexpected remaining pods, details: %v", detailsCSV)
			}
		})
	}
}

func Test_podPlan_execute_PruneFailureDoesNotBlockCreate(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1.AddToScheme(scheme))

	model := &v1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-mdl",
			Namespace: "default",
			UID:       "model-uid-1",
		},
	}
	prunedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "old-failed",
			Namespace: "default",
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(model, prunedPod).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == prunedPod.Name {
					return errors.New("admission webhook denied deletion")
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	plan := &podPlan{
		model: model,
		toCreate: []*corev1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "replacement-pod",
					Namespace: "default",
				},
			},
		},
		toPrune: []*corev1.Pod{prunedPod},
	}

	changed, err := plan.execute(context.Background(), cl, scheme)
	require.NoError(t, err)
	require.True(t, changed)

	var created corev1.Pod
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "replacement-pod"}, &created))

	pruned, pruneErr := plan.prune(context.Background(), cl)
	require.Error(t, pruneErr)
	require.False(t, pruned)
}

func Test_podPlan_prune_SetsUIDPrecondition(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1.AddToScheme(scheme))

	model := &v1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-mdl",
			Namespace: "default",
		},
	}

	// Same name as the stale terminal pod, but a different UID (recreated active pod).
	replacementSameName := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "reused-pod-name",
			Namespace: "default",
			UID:       types.UID("uid-new-active"),
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	var gotPreconditionUID types.UID
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(model, replacementSameName).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				delOpts := &client.DeleteOptions{}
				for _, opt := range opts {
					opt.ApplyToDelete(delOpts)
				}
				if delOpts.Preconditions != nil && delOpts.Preconditions.UID != nil {
					gotPreconditionUID = *delOpts.Preconditions.UID
					var current corev1.Pod
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &current); err != nil {
						return err
					}
					if current.UID != gotPreconditionUID {
						return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, obj.GetName(), errors.New("UID precondition failed"))
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	staleTerminalPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "reused-pod-name",
			Namespace: "default",
			UID:       types.UID("uid-old-terminal"),
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed},
	}

	plan := &podPlan{
		model:   model,
		toPrune: []*corev1.Pod{staleTerminalPod},
	}

	pruned, err := plan.prune(context.Background(), cl)
	require.Error(t, err)
	require.True(t, apierrors.IsConflict(err))
	require.False(t, pruned)
	require.Equal(t, types.UID("uid-old-terminal"), gotPreconditionUID)

	// The newer same-name active pod must still exist untouched.
	var stillPresent corev1.Pod
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(replacementSameName), &stillPresent))
	require.Equal(t, types.UID("uid-new-active"), stillPresent.UID)
}

func Test_sortPodsByDeletionOrder(t *testing.T) {
	cases := []struct {
		name string
		pods []corev1.Pod
		want []string
	}{
		{
			name: "empty",
			pods: []corev1.Pod{},
			want: nil,
		},
		{
			name: "hash comparison",
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "expected-hash-pod",
						Labels: map[string]string{
							v1.PodHashLabel: testNewHash,
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "old-hash-pod",
						Labels: map[string]string{
							v1.PodHashLabel: "old-hash",
						},
					},
				},
			},
			want: []string{
				"old-hash-pod",
				"expected-hash-pod",
			},
		},
		{
			name: "ready comparison",
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ready-pod",
					},
					Status: corev1.PodStatus{
						Conditions: []corev1.PodCondition{
							{
								Type:   corev1.PodReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "not-ready-pod",
					},
				},
			},
			want: []string{
				"not-ready-pod",
				"ready-pod",
			},
		},
		{
			name: "scheduled comparison",
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "scheduled-pod",
					},
					Spec: corev1.PodSpec{
						NodeName: "node",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "unscheduled-pod",
					},
				},
			},
			want: []string{
				"unscheduled-pod",
				"scheduled-pod",
			},
		},
		{
			name: "creation time comparison",
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "old-pod",
						CreationTimestamp: testOldTS,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "young-pod",
						CreationTimestamp: testYoungTS,
					},
				},
			},
			want: []string{
				"young-pod",
				"old-pod",
			},
		},
		{
			name: "all",
			pods: []corev1.Pod{
				youngReadyScheduledOldHashPod(),
				youngUnreadyScheduledNewHashPod(),
				youngUnreadyUnscheduledOldHashPod(),
				oldUnreadyUnscheduledOldHashPod(),
				youngUnreadyScheduledOldHashPod(),
				youngReadyScheduledNewHashPod(),
				oldUnreadyScheduledNewHashPod(),
			},
			want: []string{
				youngUnreadyUnscheduledOldHashPod().Name,
				oldUnreadyUnscheduledOldHashPod().Name,
				youngUnreadyScheduledOldHashPod().Name,
				youngUnreadyScheduledNewHashPod().Name,
				oldUnreadyScheduledNewHashPod().Name,
				youngReadyScheduledOldHashPod().Name,
				youngReadyScheduledNewHashPod().Name,
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Run a lot of times with random input ordering.
			for i := 0; i < 10000; i++ {
				// Copy the slice to avoid modifying the original slice.
				pods := append([]corev1.Pod(nil), c.pods...)

				randomizePodOrder(pods)

				sortPodsByDeletionOrder(pods, testNewHash)

				var namesAfter []string
				for _, p := range pods {
					namesAfter = append(namesAfter, p.Name)
				}
				require.Equal(t, c.want, namesAfter)
			}
		})
	}
}

func randomizePodOrder(pods []corev1.Pod) {
	for i := range pods {
		j := rand.Intn(len(pods))
		pods[i], pods[j] = pods[j], pods[i]
	}
}

func youngReadyScheduledNewHashPod() corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "young-ready-scheduled-new-hash-pod",
			Labels: map[string]string{
				v1.PodHashLabel: testNewHash,
			},
			CreationTimestamp: testYoungTS,
		},
		Spec: corev1.PodSpec{
			NodeName: "node",
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
}

func youngReadyScheduledOldHashPod() corev1.Pod {

	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "young-ready-scheduled-old-hash-pod",
			Labels: map[string]string{
				v1.PodHashLabel: "old-hash",
			},
			CreationTimestamp: testYoungTS,
		},
		Spec: corev1.PodSpec{
			NodeName: "node",
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
}

func youngUnreadyScheduledOldHashPod() corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "young-unready-scheduled-old-hash-pod",
			Labels: map[string]string{
				v1.PodHashLabel: "old-hash",
			},
			CreationTimestamp: testYoungTS,
		},
		Spec: corev1.PodSpec{
			NodeName: "node",
		},
	}
}

func oldUnreadyScheduledNewHashPod() corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "old-unready-scheduled-new-hash-pod",
			Labels: map[string]string{
				v1.PodHashLabel: testNewHash,
			},
			CreationTimestamp: testOldTS,
		},
		Spec: corev1.PodSpec{
			NodeName: "node",
		},
	}
}

func youngUnreadyScheduledNewHashPod() corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "young-unready-scheduled-new-hash-pod",
			Labels: map[string]string{
				v1.PodHashLabel: testNewHash,
			},
			CreationTimestamp: testYoungTS,
		},
		Spec: corev1.PodSpec{
			NodeName: "node",
		},
	}
}

func youngUnreadyUnscheduledOldHashPod() corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "young-unready-unscheduled-old-hash-pod",
			Labels: map[string]string{
				v1.PodHashLabel: "old-hash",
			},
			CreationTimestamp: testYoungTS,
		},
	}
}

func oldUnreadyUnscheduledOldHashPod() corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "old-unready-unscheduled-old-hash-pod",
			Labels: map[string]string{
				v1.PodHashLabel: "old-hash",
			},
			CreationTimestamp: testOldTS,
		},
	}
}
