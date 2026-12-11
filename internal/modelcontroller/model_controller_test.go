package modelcontroller

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"context"

	v1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/kubeai-project/kubeai/internal/config"
	"github.com/kubeai-project/kubeai/internal/k8sutils"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func Test_getModelConfig(t *testing.T) {
	r := ModelReconciler{
		ResourceProfiles: map[string]config.ResourceProfile{
			"none": {},
			"my-gpu": {
				Limits: corev1.ResourceList{
					"nvidia.com/gpu": resource.MustParse("1"),
				},
				Requests: corev1.ResourceList{
					"memory": resource.MustParse("24Gi"),
				},
				NodeSelector: map[string]string{
					"my-gpu": "true",
				},
				Affinity: &corev1.Affinity{
					NodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{
								{
									MatchExpressions: []corev1.NodeSelectorRequirement{
										{
											Key:      "my-gpu-key",
											Operator: corev1.NodeSelectorOpIn,
											Values:   []string{"my-gpu-val"},
										},
									},
								},
							},
						},
					},
				},
				Tolerations: []corev1.Toleration{
					{
						Key:      "my-gpu-toleration",
						Operator: corev1.TolerationOpExists,
						Effect:   corev1.TaintEffectNoSchedule,
					},
				},
			},
			"tolerations-only": {
				Tolerations: []corev1.Toleration{
					{
						Key:      "toleration1",
						Operator: corev1.TolerationOpExists,
						Effect:   corev1.TaintEffectNoSchedule,
					},
					{
						Key:      "toleration2",
						Operator: corev1.TolerationOpExists,
						Effect:   corev1.TaintEffectNoSchedule,
					},
				},
			},
		},
		ModelServers: config.ModelServers{
			VLLM: config.ModelServer{
				Images: map[string]string{
					"default": "default-vllm-image",
				},
			},
		},
	}

	cases := []struct {
		name     string
		input    *v1.Model
		expected ModelConfig
	}{
		{
			name: "basic",
			input: &v1.Model{
				Spec: v1.ModelSpec{
					Engine:          v1.VLLMEngine,
					ResourceProfile: "my-gpu:2",
					URL:             "hf://some-repo/some-model",
				},
			},
			expected: ModelConfig{
				Image: "default-vllm-image",
				ResourceProfile: config.ResourceProfile{
					Limits: corev1.ResourceList{
						"nvidia.com/gpu": resource.MustParse("2"),
					},
					Requests: corev1.ResourceList{
						"memory": resource.MustParse("48Gi"),
					},
					NodeSelector: map[string]string{
						"my-gpu": "true",
					},
					Affinity: &corev1.Affinity{
						NodeAffinity: &corev1.NodeAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
								NodeSelectorTerms: []corev1.NodeSelectorTerm{
									{
										MatchExpressions: []corev1.NodeSelectorRequirement{
											{
												Key:      "my-gpu-key",
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{"my-gpu-val"},
											},
										},
									},
								},
							},
						},
					},
					Tolerations: []corev1.Toleration{
						{
							Key:      "my-gpu-toleration",
							Operator: corev1.TolerationOpExists,
							Effect:   corev1.TaintEffectNoSchedule,
						},
					},
				},
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			model := c.input
			config, err := r.getModelConfig(model)
			require.NoError(t, err)
			requireEqualJSON(t, c.expected, config)
		})
	}
}

func requireEqualJSON(t *testing.T, a, b interface{}) {
	jsonA, err := json.Marshal(a)
	require.NoError(t, err)
	jsonB, err := json.Marshal(b)
	require.NoError(t, err)
	require.JSONEq(t, string(jsonA), string(jsonB))
}

func TestReconcileHeadlessService(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1.AddToScheme(scheme)

	const testModelUID = "12345678-1234-1234-1234-123456789012"
	model := &v1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-model",
			Namespace: "default",
			UID:       types.UID(testModelUID),
		},
		Spec: v1.ModelSpec{
			Engine: v1.VLLMEngine,
		},
	}
	svcName := "test-model-123456"

	t.Run("external_creates_service", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(scheme).Build()
		r := ModelReconciler{
			Client:    cl,
			Scheme:    scheme,
			ProxyMode: config.ProxyModeExternal,
		}

		err := r.reconcileHeadlessService(context.Background(), model, ModelConfig{})
		require.NoError(t, err)

		var svc corev1.Service
		err = cl.Get(context.Background(), types.NamespacedName{Name: svcName, Namespace: "default"}, &svc)
		require.NoError(t, err)

		require.Equal(t, corev1.ClusterIPNone, svc.Spec.ClusterIP)
		require.Equal(t, "test-model", svc.Spec.Selector["kubeai.org/model"])
		require.Equal(t, testModelUID, svc.Spec.Selector["kubeai.org/model-uid"])
		require.Equal(t, int32(8000), svc.Spec.Ports[0].Port)
		require.Equal(t, intstr.FromInt32(8000), svc.Spec.Ports[0].TargetPort)
		require.Equal(t, 1, len(svc.OwnerReferences))
		require.Equal(t, "test-model", svc.OwnerReferences[0].Name)
	})

	t.Run("internal_deletes_service", func(t *testing.T) {
		existingSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      svcName,
				Namespace: "default",
			},
			Spec: corev1.ServiceSpec{
				ClusterIP: corev1.ClusterIPNone,
			},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingSvc).Build()
		r := ModelReconciler{
			Client:    cl,
			Scheme:    scheme,
			ProxyMode: config.ProxyModeInternal,
		}

		err := r.reconcileHeadlessService(context.Background(), model, ModelConfig{})
		require.NoError(t, err)

		var svc corev1.Service
		err = cl.Get(context.Background(), types.NamespacedName{Name: svcName, Namespace: "default"}, &svc)
		require.Error(t, err) // Should be not found
	})
}

func TestReconcile_FailedPodRecoveryBackoffAndRetention(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1.AddToScheme(scheme))

	clk := clocktesting.NewFakeClock(time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC))

	model := &v1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "opt-125m",
			Namespace: "default",
			UID:       types.UID("model-uid-123456"),
			Labels: map[string]string{
				v1.ModelFeatureLabelDomain + "/" + v1.ModelFeatureTextGeneration: "true",
			},
		},
		Spec: v1.ModelSpec{
			Engine:          v1.VLLMEngine,
			URL:             "hf://facebook/opt-125m",
			Features:        []v1.ModelFeature{v1.ModelFeatureTextGeneration},
			ResourceProfile: "gpu:1",
			MinReplicas:     1,
			Replicas:        ptr.To[int32](1),
		},
	}

	r := &ModelReconciler{
		Scheme: scheme,
		ResourceProfiles: map[string]config.ResourceProfile{
			"gpu": {
				Limits:   corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
				Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			},
		},
		ModelServers: config.ModelServers{
			VLLM: config.ModelServer{
				Images: map[string]string{"default": "vllm/vllm-openai:test"},
			},
		},
		podFailureBackoff: newPodFailureBackoff(5*time.Second, 5*time.Minute, clk),
	}

	modelCfg, err := r.getModelConfig(model)
	require.NoError(t, err)
	expectedHash := k8sutils.PodHash(r.vLLMPodForModel(model, modelCfg).Spec)

	failedPod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "model-opt-125m-failed-1",
			Namespace:         "default",
			UID:               types.UID("uid-failed-1"),
			CreationTimestamp: metav1.NewTime(clk.Now().Add(-10 * time.Minute)),
			Labels: map[string]string{
				v1.PodModelLabel: model.Name,
				v1.PodHashLabel:  expectedHash,
			},
		},
		Status: corev1.PodStatus{
			Phase:  corev1.PodFailed,
			Reason: "UnexpectedAdmissionError",
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(model).
		WithObjects(model, failedPod1).
		Build()
	r.Client = cl

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: model.Name, Namespace: model.Namespace}}

	// 1. First failure: immediately creates a replacement pod while retaining failedPod1.
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)

	var pods corev1.PodList
	require.NoError(t, cl.List(ctx, &pods, client.InNamespace(model.Namespace), client.MatchingLabels{v1.PodModelLabel: model.Name}))
	require.Len(t, pods.Items, 2)

	var replacement *corev1.Pod
	for i := range pods.Items {
		if pods.Items[i].Name != failedPod1.Name {
			replacement = &pods.Items[i]
		}
	}
	require.NotNil(t, replacement)

	// Fake client does not populate CreationTimestamp on Create; set it as the API server would.
	replacement.CreationTimestamp = metav1.NewTime(clk.Now())
	require.NoError(t, cl.Update(ctx, replacement))

	// Mark the replacement Pending (waiting for GPU hardware).
	replacement.Status.Phase = corev1.PodPending
	require.NoError(t, cl.Status().Update(ctx, replacement))

	// 2. While replacement is Pending, Reconcile creates nothing and reports All=1, Ready=0.
	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)

	require.NoError(t, cl.List(ctx, &pods, client.InNamespace(model.Namespace), client.MatchingLabels{v1.PodModelLabel: model.Name}))
	require.Len(t, pods.Items, 2)

	var updatedModel v1.Model
	require.NoError(t, cl.Get(ctx, req.NamespacedName, &updatedModel))
	require.Equal(t, int32(1), updatedModel.Status.Replicas.All)
	require.Equal(t, int32(0), updatedModel.Status.Replicas.Ready)

	// 3. Consecutive failure: replacement also transitions to Failed -> backs off 5s, no 3rd pod created.
	clk.Step(1 * time.Second)
	replacement.Status.Phase = corev1.PodFailed
	require.NoError(t, cl.Status().Update(ctx, replacement))

	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 5*time.Second, res.RequeueAfter)

	require.NoError(t, cl.List(ctx, &pods, client.InNamespace(model.Namespace), client.MatchingLabels{v1.PodModelLabel: model.Name}))
	require.Len(t, pods.Items, 2)

	require.NoError(t, cl.Get(ctx, req.NamespacedName, &updatedModel))
	require.Equal(t, int32(0), updatedModel.Status.Replicas.All)
	require.Equal(t, int32(0), updatedModel.Status.Replicas.Ready)

	// 4. Retention cap during backoff: with 4 Failed pods total, Reconcile prunes the oldest
	//    Failed pod while still deferring creation.
	for i, name := range []string{"model-opt-125m-failed-3", "model-opt-125m-failed-4"} {
		extra := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         "default",
				UID:               types.UID("uid-" + name),
				CreationTimestamp: metav1.NewTime(clk.Now().Add(time.Duration(i+1) * time.Second)),
				Labels: map[string]string{
					v1.PodModelLabel: model.Name,
					v1.PodHashLabel:  expectedHash,
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodFailed},
		}
		require.NoError(t, cl.Create(ctx, extra))
	}

	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 10*time.Second, res.RequeueAfter)

	require.NoError(t, cl.List(ctx, &pods, client.InNamespace(model.Namespace), client.MatchingLabels{v1.PodModelLabel: model.Name}))
	require.Len(t, pods.Items, 3)
	for _, p := range pods.Items {
		require.NotEqual(t, failedPod1.Name, p.Name, "oldest failed pod should have been pruned")
	}

	// 5. Deleting a Model without a finalizer (NotFound on Reconcile) forgets backoff state.
	require.Contains(t, r.podFailureBackoff.entries, req.NamespacedName.String())
	require.NoError(t, cl.Delete(ctx, &updatedModel))
	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)
	require.NotContains(t, r.podFailureBackoff.entries, req.NamespacedName.String())
}

func TestReconcile_BackoffDefersZeroSurgeRolloutDeletionOnScaleDown(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1.AddToScheme(scheme))

	clk := clocktesting.NewFakeClock(time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC))

	model := &v1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rollout-model",
			Namespace: "default",
			UID:       types.UID("model-uid-rollout"),
			Labels: map[string]string{
				v1.ModelFeatureLabelDomain + "/" + v1.ModelFeatureTextGeneration: "true",
			},
		},
		Spec: v1.ModelSpec{
			Engine:          v1.VLLMEngine,
			URL:             "hf://facebook/opt-125m",
			Features:        []v1.ModelFeature{v1.ModelFeatureTextGeneration},
			ResourceProfile: "gpu:1",
			MinReplicas:     1,
			Replicas:        ptr.To[int32](2),
		},
	}

	r := &ModelReconciler{
		Scheme: scheme,
		ModelRollouts: config.ModelRollouts{
			Surge: 0,
		},
		ResourceProfiles: map[string]config.ResourceProfile{
			"gpu": {
				Limits:   corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
				Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			},
		},
		ModelServers: config.ModelServers{
			VLLM: config.ModelServer{
				Images: map[string]string{"default": "vllm/vllm-openai:test"},
			},
		},
		podFailureBackoff: newPodFailureBackoff(5*time.Second, 5*time.Minute, clk),
	}

	modelCfg, err := r.getModelConfig(model)
	require.NoError(t, err)
	expectedHash := k8sutils.PodHash(r.vLLMPodForModel(model, modelCfg).Spec)

	readyOldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "model-rollout-old-ready",
			Namespace:         "default",
			UID:               types.UID("uid-old-ready"),
			CreationTimestamp: metav1.NewTime(clk.Now().Add(-10 * time.Minute)),
			Labels: map[string]string{
				v1.PodModelLabel: model.Name,
				v1.PodHashLabel:  "old-hash",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	failedNew1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "model-rollout-new-failed-1",
			Namespace:         "default",
			UID:               types.UID("uid-new-failed-1"),
			CreationTimestamp: metav1.NewTime(clk.Now().Add(-2 * time.Minute)),
			Labels: map[string]string{
				v1.PodModelLabel: model.Name,
				v1.PodHashLabel:  expectedHash,
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed},
	}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(model).
		WithObjects(model, readyOldPod, failedNew1).
		Build()
	r.Client = cl

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: model.Name, Namespace: model.Namespace}}

	// 1. First new-hash failure at replicas=2 creates a replacement immediately and arms backoff.
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)

	var pods corev1.PodList
	require.NoError(t, cl.List(ctx, &pods, client.InNamespace(model.Namespace), client.MatchingLabels{v1.PodModelLabel: model.Name}))
	var failedNew2 *corev1.Pod
	for i := range pods.Items {
		name := pods.Items[i].Name
		if name != readyOldPod.Name && name != failedNew1.Name {
			failedNew2 = &pods.Items[i]
		}
	}
	require.NotNil(t, failedNew2)

	// 2. Replacement fails too -> enters 5s backoff.
	clk.Step(1 * time.Second)
	failedNew2.Status.Phase = corev1.PodFailed
	require.NoError(t, cl.Status().Update(ctx, failedNew2))

	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 5*time.Second, res.RequeueAfter)

	// 3. Scale down from 2 -> 1 during backoff: planner wants to roll out readyOldPod
	//    (delete readyOldPod + create replacement), but backoff defers creation and MUST
	//    also defer deleting readyOldPod so the last serving replica stays online.
	var stored v1.Model
	require.NoError(t, cl.Get(ctx, req.NamespacedName, &stored))
	stored.Spec.Replicas = ptr.To[int32](1)
	require.NoError(t, cl.Update(ctx, &stored))

	clk.Step(1 * time.Second)
	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 4*time.Second, res.RequeueAfter)

	var stillServing corev1.Pod
	require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(readyOldPod), &stillServing), "last serving replica must not be deleted while replacement creation is deferred")
}

func TestReconcile_RetainsNewlyFailedPodWithStaleTimestamps(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1.AddToScheme(scheme))

	baseTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clk := clocktesting.NewFakeClock(baseTime)

	model := &v1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stale-ts-model",
			Namespace: "default",
			UID:       types.UID("model-uid-stale-ts"),
			Labels: map[string]string{
				v1.ModelFeatureLabelDomain + "/" + v1.ModelFeatureTextGeneration: "true",
			},
		},
		Spec: v1.ModelSpec{
			Engine:          v1.VLLMEngine,
			URL:             "hf://facebook/opt-125m",
			Features:        []v1.ModelFeature{v1.ModelFeatureTextGeneration},
			ResourceProfile: "gpu:1",
			MinReplicas:     1,
			Replicas:        ptr.To[int32](1),
		},
	}

	r := &ModelReconciler{
		Scheme: scheme,
		ResourceProfiles: map[string]config.ResourceProfile{
			"gpu": {
				Limits:   corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
				Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			},
		},
		ModelServers: config.ModelServers{
			VLLM: config.ModelServer{
				Images: map[string]string{"default": "vllm/vllm-openai:test"},
			},
		},
		podFailureBackoff: newPodFailureBackoff(5*time.Second, 5*time.Minute, clk),
	}

	modelCfg, err := r.getModelConfig(model)
	require.NoError(t, err)
	expectedHash := k8sutils.PodHash(r.vLLMPodForModel(model, modelCfg).Spec)

	// A Pending pod created 14 days ago with stale StartTime and condition timestamps,
	// and no terminated container status.
	twoWeeksAgo := metav1.NewTime(baseTime.Add(-7 * 24 * time.Hour))
	stalePendingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pod-pending-stale",
			Namespace:         "default",
			UID:               types.UID("uid-pending-stale"),
			CreationTimestamp: twoWeeksAgo,
			Labels: map[string]string{
				v1.PodModelLabel: model.Name,
				v1.PodHashLabel:  expectedHash,
			},
		},
		Status: corev1.PodStatus{
			Phase:     corev1.PodPending,
			StartTime: &twoWeeksAgo,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: twoWeeksAgo},
			},
		},
	}

	// Three pods that failed one week ago (baseTime).
	oldFailed := make([]client.Object, 0, 3)
	for i := 1; i <= 3; i++ {
		ts := metav1.NewTime(baseTime.Add(time.Duration(i) * time.Minute))
		oldFailed = append(oldFailed, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "pod-old-failed-" + string(rune('0'+i)),
				Namespace:         "default",
				UID:               types.UID("uid-old-failed-" + string(rune('0'+i))),
				CreationTimestamp: ts,
				Labels: map[string]string{
					v1.PodModelLabel: model.Name,
					v1.PodHashLabel:  expectedHash,
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodFailed,
			},
		})
	}

	objs := append([]client.Object{model, stalePendingPod}, oldFailed...)
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(model).
		WithObjects(objs...).
		Build()
	r.Client = cl

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: model.Name, Namespace: model.Namespace}}

	// Reconcile at baseTime so the controller observes the 3 week-old terminal pods.
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)

	// One week later, the stale Pending pod is rejected into Failed with no new status timestamps.
	clk.Step(7 * 24 * time.Hour)
	var podToFail corev1.Pod
	require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(stalePendingPod), &podToFail))
	podToFail.Status.Phase = corev1.PodFailed
	podToFail.Status.Reason = "UnexpectedAdmissionError"
	require.NoError(t, cl.Status().Update(ctx, &podToFail))

	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)

	// Expect: 1 new replacement pod + 3 retained terminal pods (today's failure kept, oldest week-old failure pruned).
	var pods corev1.PodList
	require.NoError(t, cl.List(ctx, &pods, client.InNamespace(model.Namespace), client.MatchingLabels{v1.PodModelLabel: model.Name}))
	require.Len(t, pods.Items, 4)

	var names []string
	for _, p := range pods.Items {
		names = append(names, p.Name)
	}
	require.Contains(t, names, stalePendingPod.Name, "newly failed pod must be retained even with stale status timestamps")
	require.NotContains(t, names, "pod-old-failed-1", "oldest previously observed failure should be pruned")
}

func TestReconcile_TransientPruneErrorRetriesAndEnforcesCap(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1.AddToScheme(scheme))

	clk := clocktesting.NewFakeClock(time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC))

	model := &v1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "prune-retry-model",
			Namespace: "default",
			UID:       types.UID("model-uid-prune-retry"),
			Labels: map[string]string{
				v1.ModelFeatureLabelDomain + "/" + v1.ModelFeatureTextGeneration: "true",
			},
		},
		Spec: v1.ModelSpec{
			Engine:          v1.VLLMEngine,
			URL:             "hf://facebook/opt-125m",
			Features:        []v1.ModelFeature{v1.ModelFeatureTextGeneration},
			ResourceProfile: "gpu:1",
			MinReplicas:     1,
			Replicas:        ptr.To[int32](1),
		},
	}

	r := &ModelReconciler{
		Scheme: scheme,
		ResourceProfiles: map[string]config.ResourceProfile{
			"gpu": {
				Limits:   corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
				Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			},
		},
		ModelServers: config.ModelServers{
			VLLM: config.ModelServer{
				Images: map[string]string{"default": "vllm/vllm-openai:test"},
			},
		},
		podFailureBackoff: newPodFailureBackoff(5*time.Second, 5*time.Minute, clk),
	}

	modelCfg, err := r.getModelConfig(model)
	require.NoError(t, err)
	expectedHash := k8sutils.PodHash(r.vLLMPodForModel(model, modelCfg).Spec)

	readyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pod-ready",
			Namespace:         "default",
			UID:               types.UID("uid-ready"),
			CreationTimestamp: metav1.NewTime(clk.Now()),
			Labels: map[string]string{
				v1.PodModelLabel: model.Name,
				v1.PodHashLabel:  expectedHash,
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	objs := []client.Object{model, readyPod}
	for i := 1; i <= 4; i++ {
		ts := metav1.NewTime(clk.Now().Add(-time.Duration(10-i) * time.Minute))
		objs = append(objs, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "pod-failed-" + string(rune('0'+i)),
				Namespace:         "default",
				UID:               types.UID("uid-failed-" + string(rune('0'+i))),
				CreationTimestamp: ts,
				Labels: map[string]string{
					v1.PodModelLabel: model.Name,
					v1.PodHashLabel:  expectedHash,
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodFailed},
		})
	}

	var deleteAttempts int
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(model).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == "pod-failed-1" {
					deleteAttempts++
					if deleteAttempts == 1 {
						return errors.New("transient apiserver error")
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()
	r.Client = cl

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: model.Name, Namespace: model.Namespace}}

	// First Reconcile hits transient error on pruning and returns an error so controller-runtime retries.
	_, err = r.Reconcile(ctx, req)
	require.Error(t, err)
	require.Equal(t, 1, deleteAttempts)

	var pods corev1.PodList
	require.NoError(t, cl.List(ctx, &pods, client.InNamespace(model.Namespace), client.MatchingLabels{v1.PodModelLabel: model.Name}))
	require.Len(t, pods.Items, 5)

	// Retry succeeds and enforces the 3-pod terminal retention cap (1 Ready + 3 Failed).
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)
	require.Equal(t, 2, deleteAttempts)

	require.NoError(t, cl.List(ctx, &pods, client.InNamespace(model.Namespace), client.MatchingLabels{v1.PodModelLabel: model.Name}))
	require.Len(t, pods.Items, 4)
	for _, p := range pods.Items {
		require.NotEqual(t, "pod-failed-1", p.Name)
	}
}

func TestReconcile_PodQuotaExceededPrunesThenRecoversOnRetry(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1.AddToScheme(scheme))

	clk := clocktesting.NewFakeClock(time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC))

	model := &v1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "quota-model",
			Namespace: "default",
			UID:       types.UID("model-uid-quota"),
			Labels: map[string]string{
				v1.ModelFeatureLabelDomain + "/" + v1.ModelFeatureTextGeneration: "true",
			},
		},
		Spec: v1.ModelSpec{
			Engine:          v1.VLLMEngine,
			URL:             "hf://facebook/opt-125m",
			Features:        []v1.ModelFeature{v1.ModelFeatureTextGeneration},
			ResourceProfile: "gpu:1",
			MinReplicas:     1,
			Replicas:        ptr.To[int32](1),
		},
	}

	r := &ModelReconciler{
		Scheme: scheme,
		ResourceProfiles: map[string]config.ResourceProfile{
			"gpu": {
				Limits:   corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
				Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			},
		},
		ModelServers: config.ModelServers{
			VLLM: config.ModelServer{
				Images: map[string]string{"default": "vllm/vllm-openai:test"},
			},
		},
		podFailureBackoff: newPodFailureBackoff(5*time.Second, 5*time.Minute, clk),
	}

	modelCfg, err := r.getModelConfig(model)
	require.NoError(t, err)
	expectedHash := k8sutils.PodHash(r.vLLMPodForModel(model, modelCfg).Spec)

	// 4 terminal pods fill a namespace count/pods=4 quota (3 retained + 1 newly failed).
	objs := []client.Object{model}
	for i := 1; i <= 4; i++ {
		ts := metav1.NewTime(clk.Now().Add(-time.Duration(10-i) * time.Minute))
		objs = append(objs, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "pod-failed-" + string(rune('0'+i)),
				Namespace:         "default",
				UID:               types.UID("uid-quota-failed-" + string(rune('0'+i))),
				CreationTimestamp: ts,
				Labels: map[string]string{
					v1.PodModelLabel: model.Name,
					v1.PodHashLabel:  expectedHash,
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodFailed},
		})
	}

	const podQuota = 4
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(model).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, isPod := obj.(*corev1.Pod); isPod {
					var existing corev1.PodList
					if err := c.List(ctx, &existing, client.InNamespace(obj.GetNamespace())); err != nil {
						return err
					}
					if len(existing.Items) >= podQuota {
						return errors.New("exceeded quota: count/pods=4")
					}
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r.Client = cl

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: model.Name, Namespace: model.Namespace}}

	// 1. Create is rejected by quota, but pruning still runs to free a slot and Reconcile returns an error for retry.
	_, err = r.Reconcile(ctx, req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeded quota")

	var pods corev1.PodList
	require.NoError(t, cl.List(ctx, &pods, client.InNamespace(model.Namespace), client.MatchingLabels{v1.PodModelLabel: model.Name}))
	require.Len(t, pods.Items, 3)
	for _, p := range pods.Items {
		require.NotEqual(t, "pod-failed-1", p.Name, "oldest failed pod should be pruned to free quota")
	}

	// 2. Retry now has quota headroom and creates the replacement pod immediately.
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)

	require.NoError(t, cl.List(ctx, &pods, client.InNamespace(model.Namespace), client.MatchingLabels{v1.PodModelLabel: model.Name}))
	require.Len(t, pods.Items, 4)

	var activeCount int
	for _, p := range pods.Items {
		if k8sutils.PodIsActive(&p) {
			activeCount++
		}
	}
	require.Equal(t, 1, activeCount, "replacement pod should have been created after quota slot was freed")
}
