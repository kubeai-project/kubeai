# Cache models with Azure Files

Downloading large model weights independently for every inference pod can increase startup latency and network consumption. With Azure Files SSD (NFS 4.1), KubeAI can cache model weights once and reuse them across replicas, nodes, and scaling events on AKS.

This guide walks you step by step through creating a shared Azure Files volume, configuring KubeAI's cache, and verifying that the model weights are cached.

![Shared filesystem model caching architecture for KubeAI with Azure Files](../diagrams/caching-shared-filesystem.excalidraw.png)

Before you begin, follow the [AKS installation guide](../installation/aks.md).

## 1. Create an Azure Files StorageClass

AKS includes the Azure Files CSI driver (`file.csi.azure.com`) by default. This example uses NFS 4.1 and Provisioned v2 so you can set throughput and IOPS separately from storage capacity.

Check your driver version before you apply the example:

- **AKS 1.35 or later:** Provisioned v2 (`PremiumV2_LRS` or `PremiumV2_ZRS`) requires Azure Files CSI driver `v1.35.0` or later.
- **AKS 1.33 or 1.34:** Use Provisioned v1 instead. Set `skuName: Premium_LRS` and omit `provisionedBandwidth` and `provisionedIops`.

**For network-isolated clusters**, add `networkEndpointType: privateEndpoint` under `parameters`. Grant the AKS cluster identity permission to create the private endpoint and link the private DNS zone to the virtual network. Before loading models, verify that nodes can resolve and reach the private endpoint.

```bash
kubectl apply -f - <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: azurefiles-ai-nfs-v2
provisioner: file.csi.azure.com
parameters:
  skuName: PremiumV2_LRS
  protocol: nfs
  provisionedBandwidth: "5120"   # 5 GiB/s independent throughput
  provisionedIops: "20000"
reclaimPolicy: Retain
volumeBindingMode: Immediate
allowVolumeExpansion: true
mountOptions:
  - nconnect=8
  - noatime
  - rsize=1048576
  - wsize=1048576
EOF
```

**Choose a share size.** The example requests 5,120 MiB/s and 20,000 IOPS. A `10Ti` Provisioned v2 share supports both. A `4Ti` share supports only 2,550 MiB/s, so you would need to lower the requested throughput.

Provisioned v2 caps each setting at [5 times its recommended value](https://learn.microsoft.com/azure/storage/files/understanding-billing) for the share size. The throughput limit is 5,620 MiB/s for `10Ti` and never exceeds 10,340 MiB/s per SSD share. With Provisioned v1, performance scales with capacity: `10Ti` provides 1,125 MiB/s and 13,240 IOPS.

## 2. Configure the KubeAI cache profile

Skip this step if you installed KubeAI with the [AKS Helm values file](https://github.com/kubeai-project/kubeai/blob/main/charts/kubeai/values-aks.yaml).

> **Important:** Set `storageSize` explicitly. KubeAI's default of `10Gi` is below the minimum for both Provisioned v2 (`32Gi`) and Provisioned v1 (`100Gi`). Choose a size that also supports the performance settings in your StorageClass.

```bash
helm upgrade --install kubeai kubeai/kubeai \
  --reuse-values -f - <<EOF
cacheProfiles:
  azurefiles-ssd-v2:
    sharedFilesystem:
      storageClassName: "azurefiles-ai-nfs-v2"
      storageSize: "10Ti"
EOF
```

## 3. Deploy a model and verify the cache

Apply a `Model` with `cacheProfile` set to `azurefiles-ssd-v2`:

```bash
kubectl apply -f - <<EOF
apiVersion: kubeai.org/v1
kind: Model
metadata:
  name: qwen25-32b-azurefiles
spec:
  features: ["TextGeneration"]
  url: "hf://Qwen/Qwen2.5-32B-Instruct"
  engine: VLLM
  resourceProfile: "nvidia-gpu-a100-80gb:1"
  cacheProfile: "azurefiles-ssd-v2"
  minReplicas: 0
  maxReplicas: 2
  args:
    - "--dtype=bfloat16"
    - "--max-model-len=4096"
EOF
```

Wait for KubeAI to create the persistent volume claim (PVC) and finish loading the model weights:

```bash
kubectl wait --timeout 15m --for=jsonpath='{.status.cache.loaded}'=true model/qwen25-32b-azurefiles
```

When the command succeeds, new replicas can read the cached weights from Azure Files instead of downloading them from Hugging Face. This also works when the model scales back up from zero replicas.

If your vLLM image supports automatic NFS4 safetensors prefetching, vLLM also prefetches checkpoint shards into the operating system's page cache.

## Troubleshooting

### Diagnose a Pending PVC with `400 InvalidHeaderValue`

If `kubectl describe pvc shared-model-cache-azurefiles-ssd-v2` reports `RESPONSE 400: InvalidHeaderValue`, check these settings:

1. **Capacity:** Set `storageSize` in `cacheProfiles` to at least `32Gi` for Provisioned v2 or `100Gi` for Provisioned v1.
2. **Throughput:** Check that the share supports `provisionedBandwidth`. For example, on Provisioned v2, use `4Ti` for 2,048 MiB/s or `10Ti` for 5,120 MiB/s.
3. **IOPS:** Check `provisionedIops` separately. A `32Gi` share allows at most 15,160 IOPS. Lowering throughput alone won't make 20,000 IOPS valid. Create a StorageClass with a lower IOPS setting or omit the override, then update the cache profile to use that class.

### Replace a Pending claim

KubeAI reads the cache profile when it creates a PVC. After correcting `storageSize` or `storageClassName`, recreate the `Pending` claim even if only the StorageClass changed.

> **Warning:** Never use this procedure on a `Bound` PVC. With `reclaimPolicy: Retain`, the persistent volume and Azure share retain the weights, and the share continues to incur charges. A replacement claim can bind to a new, empty share. Recover the retained volume manually, or delete it and the share only if you no longer need the data.

**Identify the loader Job.** These commands assume the `kubeai` Helm release shown above. Set `MODEL_NAMESPACE` to the affected Model's namespace and `RELEASE_NAMESPACE` to the Helm release's namespace. They can differ when KubeAI watches Models in another namespace.

```bash
MODEL_NAMESPACE=default
RELEASE_NAMESPACE=default
kubectl -n "$MODEL_NAMESPACE" get jobs -o custom-columns='JOB:.metadata.name,OWNER:.metadata.ownerReferences[*].name,CLAIMS:.spec.template.spec.volumes[*].persistentVolumeClaim.claimName'
kubectl -n "$MODEL_NAMESPACE" describe pvc shared-model-cache-azurefiles-ssd-v2
kubectl -n "$RELEASE_NAMESPACE" get deployment kubeai -o custom-columns='REPLICAS:.spec.replicas,SELECTOR:.spec.selector.matchLabels'
```

Stop if the PVC isn't `Pending`, other workloads use it, or you can't verify the loader's Model owner and claim. Replace `LOADER_JOB_NAME` with that Job's name.

**Schedule a maintenance window.** Scaling KubeAI to zero interrupts API traffic and reconciliation for all Models it manages. It also prevents the controller from recreating the loader during recovery.

Before scaling down, verify the Deployment name and selector, record the original replica count, and pause any automation that might scale KubeAI back up.

```bash
kubectl -n "$RELEASE_NAMESPACE" scale deployment/kubeai --replicas=0
kubectl -n "$RELEASE_NAMESPACE" get pods -l app.kubernetes.io/name=kubeai,app.kubernetes.io/instance=kubeai
```

**Replace the claim.** Repeat the Pod query until it succeeds and returns no Pods, including terminating ones. Only then run the following commands. They check that the claim is `Pending` before deleting the Job and again after the loader's Pods are gone. The deletion request uses the UID and resource version from the second check, so the API server rejects it if the claim changes or is replaced before deletion.

```bash
(
  set -e
  : "${MODEL_NAMESPACE:?Set MODEL_NAMESPACE before running recovery}"
  pvc=shared-model-cache-azurefiles-ssd-v2
  pending() {
    snapshot=$(kubectl -n "$MODEL_NAMESPACE" get pvc "$pvc" -o jsonpath='{.status.phase}{"\t"}{.metadata.uid}{"\t"}{.metadata.resourceVersion}')
    read -r phase uid resource_version <<< "$snapshot"
    if [ "$phase" != Pending ] || [ -z "$uid" ] || [ -z "$resource_version" ]; then
      echo "Stopping: $pvc is not Pending or its UID/resource version is missing (phase: $phase)." >&2
      exit 1
    fi
  }
  pending
  kubectl -n "$MODEL_NAMESPACE" delete job LOADER_JOB_NAME --cascade=foreground --wait=true --timeout=120s
  pending
  kubectl delete --raw="/api/v1/namespaces/$MODEL_NAMESPACE/persistentvolumeclaims/$pvc" -f - <<EOF
{
  "apiVersion": "v1",
  "kind": "DeleteOptions",
  "preconditions": {
    "uid": "$uid",
    "resourceVersion": "$resource_version"
  }
}
EOF
  kubectl -n "$MODEL_NAMESPACE" wait --for=delete "pvc/$pvc" --timeout=120s
)
```

If a command fails, stop and inspect the Job, Pods, and PVC. A failed precondition means the PVC changed; don't retry deletion without the preconditions. Don't force deletion or remove finalizers. If you abort recovery, restore service only when no deletion is in progress.

**Restore KubeAI.** Wait for deletion to finish before resuming reconciliation. Replace `ORIGINAL_COUNT` with the replica count you recorded. Resume any paused automation after the rollout completes.

```bash
kubectl -n "$RELEASE_NAMESPACE" scale deployment/kubeai --replicas=ORIGINAL_COUNT
kubectl -n "$RELEASE_NAMESPACE" rollout status deployment/kubeai
kubectl -n "$MODEL_NAMESPACE" get pvc shared-model-cache-azurefiles-ssd-v2
```

### Check the claim and loader Job

Check the PVC and KubeAI's cache loader Job:

```bash
kubectl get pvc shared-model-cache-azurefiles-ssd-v2
kubectl get jobs
```
