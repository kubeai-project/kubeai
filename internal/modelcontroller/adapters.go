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
			if err := r.updatePodAddLabel(ctx, param.pod, v1.PodAdapterLabel(adapter.Name), k8sutils.StringHash(adapter.URL)); err != nil {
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

	// The loader reads the same model sources as the server, so it needs the
	// server's mounts as well. Without them a CA bundle mounted for the model
	// (AWS_CA_BUNDLE for a private S3 CA, for example) is missing from the
	// container that downloads the adapter.
	var serverMounts []corev1.VolumeMount
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name != serverContainerName {
			continue
		}
		for _, mount := range podSpec.Containers[i].VolumeMounts {
			if mount.Name != adaptersVolName {
				serverMounts = append(serverMounts, mount)
			}
		}
	}

	loaderContainer := corev1.Container{
		Name:            loaderContainerName,
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env:             env,
		SecurityContext: r.ModelServerPods.ModelContainerSecurityContext,
		Command:         []string{"sleep", "infinity"},
		VolumeMounts: append([]corev1.VolumeMount{
			{
				Name:      adaptersVolName,
				MountPath: adaptersRootDir,
			},
		}, serverMounts...),
	}
	podSpec.Containers = append(podSpec.Containers, loaderContainer)
	r.modelAuthCredentialsForAllSources().applyToPodSpec(podSpec, len(podSpec.Containers)-1)
	r.modelEnvFrom(m).applyToPodSpec(podSpec, len(podSpec.Containers)-1)
	dedupeVolumeMounts(&podSpec.Containers[len(podSpec.Containers)-1])
}

// syncAdapterLoaderMounts gives the adapter loader the server mounts that
// exist after the model server pod patches are applied. A patch can add a mount
// the loader needs to download adapters, such as a CA bundle for a private S3
// endpoint, and the pod builder runs before those patches.
func syncAdapterLoaderMounts(podSpec *corev1.PodSpec) {
	loader := -1
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name == loaderContainerName {
			loader = i
			break
		}
	}
	if loader < 0 {
		return
	}

	loaderContainer := &podSpec.Containers[loader]

	// A JSON patch may remove or replace a volume the loader still mounts. The
	// API server rejects a pod whose mount names a volume it does not declare,
	// and a replaced volume can reuse the same mount path, so drop those mounts
	// before they can block the replacement.
	volumes := make(map[string]struct{}, len(podSpec.Volumes))
	for _, volume := range podSpec.Volumes {
		volumes[volume.Name] = struct{}{}
	}
	kept := loaderContainer.VolumeMounts[:0]
	for _, mount := range loaderContainer.VolumeMounts {
		if _, ok := volumes[mount.Name]; ok {
			kept = append(kept, mount)
		}
	}
	loaderContainer.VolumeMounts = kept

	// Add the server mounts the loader is missing instead of rebuilding the
	// list, so mounts that only the loader has, such as the credentials mount
	// modelAuthCredentialsForAllSources adds, survive the sync.
	mounted := make(map[string]struct{}, len(loaderContainer.VolumeMounts))
	for _, mount := range loaderContainer.VolumeMounts {
		mounted[mount.MountPath] = struct{}{}
	}
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name != serverContainerName {
			continue
		}
		for _, mount := range podSpec.Containers[i].VolumeMounts {
			if mount.Name == adaptersVolName {
				continue
			}
			if _, ok := mounted[mount.MountPath]; ok {
				continue
			}
			loaderContainer.VolumeMounts = append(loaderContainer.VolumeMounts, mount)
			mounted[mount.MountPath] = struct{}{}
		}
	}
	dedupeVolumeMounts(loaderContainer)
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

// dedupeVolumeMounts keeps the first mount for each path, so a container that
// received the same volume through two code paths still mounts it once.
func dedupeVolumeMounts(c *corev1.Container) {
	seen := make(map[string]bool, len(c.VolumeMounts))
	kept := c.VolumeMounts[:0]
	for _, mount := range c.VolumeMounts {
		if seen[mount.MountPath] {
			continue
		}
		seen[mount.MountPath] = true
		kept = append(kept, mount)
	}
	c.VolumeMounts = kept
}
