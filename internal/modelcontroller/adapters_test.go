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
