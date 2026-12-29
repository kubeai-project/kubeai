package modelcontroller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	v1 "github.com/kubeai-project/kubeai/api/k8s/v1"
	"github.com/kubeai-project/kubeai/internal/k8sutils"
	"github.com/kubeai-project/kubeai/internal/vllmclient"
	corev1 "k8s.io/api/core/v1"
)

const (
	loaderContainerName = "loader"
)

// reconcileAdapters ensures that the specified adapters are loaded in the model server pods.
// Loaded adapters are identified by the presence of a Pod label with the adapter name and the hash
// of the adapter URL.
// At request-time, the endpoint resolver will inspect these labels to determine which adapters
// are loaded in the pod.
// Adapters are lost when the server container restarts. The labels are reset in that case, so
// that the adapters are loaded again and the pod gets no requests for them until then.
func (r *ModelReconciler) reconcileAdapters(ctx context.Context, pods []*corev1.Pod, adapters []v1.Adapter) error {
	type reconcileParam struct {
		pod         *corev1.Pod
		toEnsure    []v1.Adapter
		toRemoveIDs []string
		engine      string
	}
	var reconcileList []reconcileParam

	for _, pod := range pods {
		param := reconcileParam{
			pod: pod,
		}

		if pod.Labels == nil {
			continue
		}
		switch pod.Labels[appKubernetesIOName] {
		case strings.ToLower(v1.VLLMEngine):
			param.engine = v1.VLLMEngine
		default:
			continue
		}

		if serverRestartedSinceAdapterLoad(pod) {
			if err := r.updatePodAdaptersNotLoaded(ctx, pod, adapters); err != nil {
				return fmt.Errorf("reset adapter labels of restarted pod %q: %w", pod.Namespace+"/"+pod.Name, err)
			}
		}

		deletionCandidates := getLabelledAdapters(pod)

		for _, adapter := range adapters {
			if k8sutils.GetLabel(pod, v1.PodAdapterLabel(adapter.Name)) != k8sutils.StringHash(adapter.URL) {
				param.toEnsure = append(param.toEnsure, adapter)
			} else {
				// Matches, so don't delete.
				delete(deletionCandidates, adapter.Name)
			}
		}

		for adapterID := range deletionCandidates {
			param.toRemoveIDs = append(param.toRemoveIDs, adapterID)
		}

		reconcileList = append(reconcileList, param)
	}

	for _, param := range reconcileList {
		// TODO: Parallelize
		addr := getPodModelServerAddr(param.pod)
		if !k8sutils.ContainerIsReady(param.pod, loaderContainerName) {
			return errReturnEarly
		}
		for _, adapter := range param.toEnsure {
			if err := r.execAdapterLoad(ctx, param.pod, adapter); err != nil {
				return fmt.Errorf("exec adapter load for pod %q: %w", param.pod.Namespace+"/"+param.pod.Name, err)
			}
			switch param.engine {
			case v1.VLLMEngine:
				if err := r.VLLMClient.LoadLoraAdapter(ctx, addr, vllmclient.LoadAdapterRequest{
					LoraName: adapter.Name,
					LoraPath: adapterDir(adapter),
					Options: vllmclient.LoadAdapterRequestOptions{
						// It is possible that the adapter is already loaded, but updating the Pod labels
						// failed. In this case, we ignore the error and continue.
						IgnoreAlreadyLoaded: true,
					},
				}); err != nil {
					return fmt.Errorf("load vllm adapter %q: %w", adapter.Name, err)
				}
			}
			if err := r.updatePodAdapterLoaded(ctx, param.pod, adapter); err != nil {
				return fmt.Errorf("update pod labels for pod %q: %w", param.pod.Namespace+"/"+param.pod.Name, err)
			}
		}
		for _, adapterID := range param.toRemoveIDs {
			if err := r.execAdapterUnload(ctx, param.pod, adapterID); err != nil {
				return fmt.Errorf("exec adapter unload for pod %q: %w", param.pod.Namespace+"/"+param.pod.Name, err)
			}
			switch param.engine {
			case v1.VLLMEngine:
				if err := r.VLLMClient.UnloadLoraAdapter(ctx, addr, vllmclient.UnloadAdapterRequest{
					LoraName: adapterID,
					Options: vllmclient.UnloadAdapterRequestOptions{
						// It is possible that the adapter is already unloaded, but updating the Pod labels
						// failed. In this case, we ignore the error and continue.
						IgnoreNotFound: true,
					},
				}); err != nil {
					return fmt.Errorf("unload vllm adapter %q: %w", adapterID, err)
				}
			}
			if err := r.updatePodRemoveLabel(ctx, param.pod, v1.PodAdapterLabel(adapterID)); err != nil {
				return fmt.Errorf("update pod labels for pod %q: %w", param.pod.Namespace+"/"+param.pod.Name, err)
			}
		}
	}

	return nil
}

func getPodModelServerAddr(pod *corev1.Pod) string {
	// Example:
	//
	// kind: Pod
	// annotations:
	//   model-pod-ip: "127.0.0.1"
	//   model-pod-port: "7000"
	//
	var ip, port string
	if pod.Annotations != nil {
		if v, ok := pod.Annotations[v1.ModelPodIPAnnotation]; ok {
			ip = v
		}
		if v, ok := pod.Annotations[v1.ModelPodPortAnnotation]; ok {
			port = v
		}
	}
	if ip == "" {
		ip = pod.Status.PodIP
	}
	return fmt.Sprintf("http://%s:%s", ip, port)
}

// execAdapterLoad executes the adapter load command in the adapter loader container.
func (r *ModelReconciler) execAdapterLoad(ctx context.Context, pod *corev1.Pod, adapter v1.Adapter) error {
	if err := r.execPod(ctx, pod, loaderContainerName, []string{
		"load", adapter.URL, adapterDir(adapter),
	}); err != nil {
		return fmt.Errorf("exec adapter load: %w", err)
	}
	return nil
}

func (r *ModelReconciler) execAdapterUnload(ctx context.Context, pod *corev1.Pod, adapterID string) error {
	if err := r.execPod(ctx, pod, loaderContainerName, []string{
		"rm", "-rf", adapterDir(v1.Adapter{Name: adapterID}),
	}); err != nil {
		return fmt.Errorf("exec adapter load: %w", err)
	}
	return nil
}

const (
	adaptersVolName = "adapters"
	adaptersRootDir = "/adapters"
)

func adapterDir(a v1.Adapter) string {
	return fmt.Sprintf("%s/%s", adaptersRootDir, a.Name)
}

func (r *ModelReconciler) patchServerAdapterLoader(podSpec *corev1.PodSpec, m *v1.Model, image string) {
	if m.Spec.Adapters == nil {
		return
	}
	var env []corev1.EnvVar
	var envKeys []string
	for key := range m.Spec.Env {
		envKeys = append(envKeys, key)
	}
	sort.Strings(envKeys)
	for _, key := range envKeys {
		env = append(env, corev1.EnvVar{
			Name:  key,
			Value: m.Spec.Env[key],
		})
	}
	podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
		Name: adaptersVolName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	})
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name == serverContainerName {
			podSpec.Containers[i].VolumeMounts = append(podSpec.Containers[i].VolumeMounts, corev1.VolumeMount{
				Name:      adaptersVolName,
				MountPath: adaptersRootDir,
				ReadOnly:  true,
			})
		}
	}

	loaderContainer := corev1.Container{
		Name:            loaderContainerName,
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env:             env,
		SecurityContext: r.ModelServerPods.ModelContainerSecurityContext,
		Command:         []string{"sleep", "infinity"},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      adaptersVolName,
				MountPath: adaptersRootDir,
			},
		},
	}
	podSpec.Containers = append(podSpec.Containers, loaderContainer)
	r.modelAuthCredentialsForAllSources().applyToPodSpec(podSpec, len(podSpec.Containers)-1)
	r.modelEnvFrom(m).applyToPodSpec(podSpec, len(podSpec.Containers)-1)
}

func getLabelledAdapters(pod *corev1.Pod) map[string]struct{} {
	ids := make(map[string]struct{})
	for k := range pod.Labels {
		if strings.HasPrefix(k, v1.PodAdapterLabelPrefix) {
			ids[strings.TrimPrefix(k, v1.PodAdapterLabelPrefix)] = struct{}{}
		}
	}
	return ids
}

// updatePodAdapterLoaded labels the pod with the adapter and stores which server container the
// adapter was loaded into.
func (r *ModelReconciler) updatePodAdapterLoaded(ctx context.Context, pod *corev1.Pod, adapter v1.Adapter) error {
	if status := serverContainerStatus(pod); status != nil {
		k8sutils.SetAnnotation(pod, v1.PodAdaptersContainerIDAnnotation, status.ContainerID)
	}
	return r.updatePodAddLabel(ctx, pod, v1.PodAdapterLabel(adapter.Name), k8sutils.StringHash(adapter.URL))
}

// updatePodAdaptersNotLoaded removes the labels of the given adapters, so that they are loaded again.
// The labels of other adapters are emptied. They are not loaded either, but their files still have
// to be deleted.
func (r *ModelReconciler) updatePodAdaptersNotLoaded(ctx context.Context, pod *corev1.Pod, adapters []v1.Adapter) error {
	for _, adapter := range adapters {
		delete(pod.Labels, v1.PodAdapterLabel(adapter.Name))
	}
	for adapterID := range getLabelledAdapters(pod) {
		pod.Labels[v1.PodAdapterLabel(adapterID)] = ""
	}
	if err := r.Update(ctx, pod); err != nil {
		return fmt.Errorf("update pod labels: %w", err)
	}
	return nil
}

// serverRestartedSinceAdapterLoad returns true if the server container is not the one that the
// labelled adapters were loaded into.
func serverRestartedSinceAdapterLoad(pod *corev1.Pod) bool {
	status := serverContainerStatus(pod)
	if status == nil || status.ContainerID == "" || !hasLoadedAdapters(pod) {
		return false
	}
	loadedInto := k8sutils.GetAnnotation(pod, v1.PodAdaptersContainerIDAnnotation)
	if loadedInto == "" {
		// The adapters were loaded by a version of KubeAI that did not store the container ID.
		return status.RestartCount > 0
	}
	return loadedInto != status.ContainerID
}

func hasLoadedAdapters(pod *corev1.Pod) bool {
	for adapterID := range getLabelledAdapters(pod) {
		if pod.Labels[v1.PodAdapterLabel(adapterID)] != "" {
			return true
		}
	}
	return false
}

func serverContainerStatus(pod *corev1.Pod) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == serverContainerName {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}
