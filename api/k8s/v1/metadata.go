package v1

const (
	PodModelLabel = "model"
	// PodHashLabel is a label key used to store the hash of the Pod spec
	// that was used to create the Pod. This is used to determine if a Pod
	// needs to be recreated.
	PodHashLabel = "pod-hash"

	ModelFeatureLabelDomain = "features.kubeai.org"

	// ModelPodIPAnnotation is the annotation key used to specify an IP
	// to use for the model Pod instead of the IP address in the status of the Pod.
	// Use in conjunction with --allow-pod-address-override for development purposes.
	ModelPodIPAnnotation   = "model-pod-ip"
	ModelPodPortAnnotation = "model-pod-port"

	ModelCacheEvictionFinalizer = "kubeai.org/cache-eviction"
)

func PVCModelAnnotation(modelName string) string {
	return "models.kubeai.org/" + modelName
}

const (
	// PodAdapterLabelPrefix is the prefix of the label keys that mark the adapters of a Pod.
	// The value is a hash of the adapter URL, or empty if the adapter is not loaded.
	PodAdapterLabelPrefix = "adapter.kubeai.org/"

	// PodAdaptersContainerIDAnnotation is the annotation key used to store the ID
	// of the server container that the adapters of the Pod were loaded into.
	PodAdaptersContainerIDAnnotation = "adapters.kubeai.org/container-id"
)

func PodAdapterLabel(adapterID string) string {
	return PodAdapterLabelPrefix + adapterID
}
