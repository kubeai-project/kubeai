package modelcontroller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/kubeai-project/kubeai/api/k8s/v1"
)

func TestPatchServerAdapterLoaderCopiesServerMounts(t *testing.T) {
	r := &ModelReconciler{}
	podSpec := &corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: serverContainerName,
			VolumeMounts: []corev1.VolumeMount{
				{Name: "ca-bundle", MountPath: "/etc/ssl/ca.pem", ReadOnly: true},
				{Name: "gcp-credentials", MountPath: "/secrets/gcp-credentials"},
			},
		}},
		Volumes: []corev1.Volume{{Name: "gcp-credentials"}},
	}
	model := &v1.Model{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"}}
	model.Spec.Adapters = []v1.Adapter{{}}

	r.patchServerAdapterLoader(podSpec, model, "loader:latest")

	var loader *corev1.Container
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name == loaderContainerName {
			loader = &podSpec.Containers[i]
		}
	}
	if loader == nil {
		t.Fatal("loader container was not added")
	}

	var found bool
	for _, mount := range loader.VolumeMounts {
		if mount.Name == "ca-bundle" && mount.MountPath == "/etc/ssl/ca.pem" {
			found = true
		}
	}
	seen := map[string]bool{}
	for _, mount := range loader.VolumeMounts {
		if seen[mount.MountPath] {
			t.Errorf("mount path %q is mounted twice: %+v", mount.MountPath, loader.VolumeMounts)
		}
		seen[mount.MountPath] = true
	}
	if !found {
		t.Errorf("loader mounts = %+v, want the server's ca-bundle mount", loader.VolumeMounts)
	}
}

func TestSyncAdapterLoaderMountsPicksUpPatchedServerMounts(t *testing.T) {
	r := &ModelReconciler{}
	podSpec := &corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: serverContainerName,
			VolumeMounts: []corev1.VolumeMount{
				{Name: "gcp-credentials", MountPath: "/secrets/gcp-credentials"},
			},
		}},
	}
	model := &v1.Model{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"}}
	model.Spec.Adapters = []v1.Adapter{{}}

	r.patchServerAdapterLoader(podSpec, model, "loader:latest")

	// A JSON patch adds the CA mount after the pod was built.
	podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name: "ca-bundle", MountPath: "/etc/ssl/ca.pem", ReadOnly: true,
	})
	podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{Name: "ca-bundle"})

	syncAdapterLoaderMounts(podSpec)

	loader := podSpec.Containers[len(podSpec.Containers)-1]
	mounts := map[string]corev1.VolumeMount{}
	for _, mount := range loader.VolumeMounts {
		if _, ok := mounts[mount.MountPath]; ok {
			t.Errorf("mount path %q is mounted twice: %+v", mount.MountPath, loader.VolumeMounts)
		}
		mounts[mount.MountPath] = mount
	}
	if _, ok := mounts["/etc/ssl/ca.pem"]; !ok {
		t.Errorf("loader mounts = %+v, want the patched ca-bundle mount", loader.VolumeMounts)
	}
	if m, ok := mounts[adaptersRootDir]; !ok || m.Name != adaptersVolName {
		t.Errorf("loader mounts = %+v, want the adapters mount kept", loader.VolumeMounts)
	}
}

func TestSyncAdapterLoaderMountsKeepsLoaderOnlyMounts(t *testing.T) {
	podSpec := &corev1.PodSpec{
		Containers: []corev1.Container{
			{
				Name: serverContainerName,
				VolumeMounts: []corev1.VolumeMount{
					{Name: adaptersVolName, MountPath: adaptersRootDir},
					{Name: "ca-bundle", MountPath: "/etc/ssl/ca.pem", ReadOnly: true},
				},
			},
			{
				Name: loaderContainerName,
				VolumeMounts: []corev1.VolumeMount{
					{Name: adaptersVolName, MountPath: adaptersRootDir},
					{Name: "gcp-credentials", MountPath: "/secrets/gcp-credentials"},
				},
			},
		},
		Volumes: []corev1.Volume{
			{Name: adaptersVolName},
			{Name: "ca-bundle"},
			{Name: "gcp-credentials"},
		},
	}

	syncAdapterLoaderMounts(podSpec)

	loader := podSpec.Containers[1]
	mounts := map[string]corev1.VolumeMount{}
	for _, mount := range loader.VolumeMounts {
		if _, ok := mounts[mount.MountPath]; ok {
			t.Errorf("mount path %q is mounted twice: %+v", mount.MountPath, loader.VolumeMounts)
		}
		mounts[mount.MountPath] = mount
	}
	if _, ok := mounts["/secrets/gcp-credentials"]; !ok {
		t.Errorf("loader mounts = %+v, want the loader-only credentials mount kept", loader.VolumeMounts)
	}
	if _, ok := mounts["/etc/ssl/ca.pem"]; !ok {
		t.Errorf("loader mounts = %+v, want the server's ca-bundle mount added", loader.VolumeMounts)
	}
}

func TestSyncAdapterLoaderMountsDropsMountsForRemovedVolumes(t *testing.T) {
	podSpec := &corev1.PodSpec{
		Containers: []corev1.Container{
			{
				Name: serverContainerName,
				VolumeMounts: []corev1.VolumeMount{
					{Name: adaptersVolName, MountPath: adaptersRootDir},
					{Name: "dshm", MountPath: "/dev/shm"},
				},
			},
			{
				Name: loaderContainerName,
				VolumeMounts: []corev1.VolumeMount{
					{Name: adaptersVolName, MountPath: adaptersRootDir},
					{Name: "dshm", MountPath: "/dev/shm"},
				},
			},
		},
		Volumes: []corev1.Volume{
			{Name: adaptersVolName},
			{Name: "dshm"},
		},
	}

	// A jsonPatch removes the server's dshm volume and the mount that uses it.
	podSpec.Containers[0].VolumeMounts = podSpec.Containers[0].VolumeMounts[:1]
	podSpec.Volumes = podSpec.Volumes[:1]

	syncAdapterLoaderMounts(podSpec)

	loader := podSpec.Containers[1]
	if len(loader.VolumeMounts) != 1 || loader.VolumeMounts[0].Name != adaptersVolName {
		t.Errorf("loader mounts = %+v, want only the adapters mount", loader.VolumeMounts)
	}
}

func TestSyncAdapterLoaderMountsHandlesReplacedVolumeAtSamePath(t *testing.T) {
	podSpec := &corev1.PodSpec{
		Containers: []corev1.Container{
			{
				Name: serverContainerName,
				VolumeMounts: []corev1.VolumeMount{
					{Name: adaptersVolName, MountPath: adaptersRootDir},
					{Name: "ca-bundle", MountPath: "/etc/ssl/ca.pem", ReadOnly: true},
				},
			},
			{
				Name: loaderContainerName,
				VolumeMounts: []corev1.VolumeMount{
					{Name: adaptersVolName, MountPath: adaptersRootDir},
					{Name: "ca-bundle", MountPath: "/etc/ssl/ca.pem", ReadOnly: true},
				},
			},
		},
		Volumes: []corev1.Volume{
			{Name: adaptersVolName},
			{Name: "ca-bundle"},
		},
	}

	// A jsonPatch swaps ca-bundle for rotated-ca at the same mount path.
	podSpec.Containers[0].VolumeMounts[1].Name = "rotated-ca"
	podSpec.Volumes[1].Name = "rotated-ca"

	syncAdapterLoaderMounts(podSpec)

	loader := podSpec.Containers[1]
	found := false
	for _, mount := range loader.VolumeMounts {
		if mount.MountPath == "/etc/ssl/ca.pem" {
			found = mount.Name == "rotated-ca"
		}
	}
	if !found {
		t.Errorf("loader mounts = %+v, want the replacement rotated-ca mount", loader.VolumeMounts)
	}
}
