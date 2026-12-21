# Cache models with Azure Files

KubeAI can manage model caches. Azure Files SSD (NFS 4.1) is supported as a pluggable backend store using the built-in AKS Azure Files CSI driver (`file.csi.azure.com`).

<br>
<img src="/diagrams/caching-shared-filesystem.excalidraw.png" alt="Shared filesystem model caching architecture for KubeAI with Azure Files" width="90%"></img>

Follow the [AKS install guide](../installation/aks.md).

## 1. Create an Azure Files SSD (NFS 4.1) StorageClass

AKS includes the `file.csi.azure.com` CSI driver by default—no manual VNet mount targets or firewall rules are required.

> **Version requirement:** Azure Files SSD Provisioned v2 (`PremiumV2_LRS` / `PremiumV2_ZRS`) requires Azure Files CSI driver `v1.35.0` or later (included in **AKS 1.35+**). On earlier AKS versions (1.33 / 1.34), use legacy Provisioned v1 (`skuName: Premium_LRS`) and omit `provisionedBandwidth` / `provisionedIops`.

On network-isolated AKS clusters, add `networkEndpointType: privateEndpoint` under `parameters` below. Grant the AKS cluster identity the network permissions needed to create the private endpoint and link the private DNS zone to the virtual network. Verify that nodes can resolve and reach the private file endpoint before loading models.

For AI model caching, **Azure Files SSD Provisioned v2 (`PremiumV2_LRS` / `PremiumV2_ZRS`)** is recommended because it lets you provision read throughput independently of storage capacity (up to 10,340 MiB/s per share):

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

> **Sizing tip:** Azure Files Provisioned v2 caps IOPS and throughput independently at [5× the recommended value](https://learn.microsoft.com/azure/storage/files/understanding-billing) for the provisioned capacity, subject to the share limits. For SSD, `4Ti` supports up to `2,550 MiB/s`, and `10Ti` supports up to `5,620 MiB/s`. If you prefer legacy Provisioned v1 (`Premium_LRS`), throughput scales directly with capacity (`10Ti` provides `1,125 MiB/s` and `13,240 IOPS`).

## 2. Configure KubeAI with the Azure Files Cache Profile

You can skip this step if you've already installed KubeAI using the [AKS Helm values file: values-aks.yaml](https://github.com/kubeai-project/kubeai/blob/main/charts/kubeai/values-aks.yaml).

> **Important:** Always set `storageSize` explicitly for Azure Files Premium SSD. KubeAI defaults `storageSize` to `10Gi`, which is below both the **`32Gi` minimum for Provisioned v2 (`PremiumV2_LRS`)** and the **`100Gi` minimum for Provisioned v1 (`Premium_LRS`)**, as well as below the capacity required for high-throughput Provisioned v2 shares.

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

## 3. Deploy a Model That Uses the Azure Files Cache Profile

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

Wait for KubeAI to dynamically provision the Azure Files PVC and finish populating the model cache:

```bash
kubectl wait --timeout 15m --for=jsonpath='{.status.cache.loaded}'=true model/qwen25-32b-azurefiles
```

This model will now be loaded directly from Azure Files SSD (NFS 4.1) on every scale-from-zero and scale-out event without re-downloading weights from Hugging Face. (If you override the vLLM image to a newer release that supports automatic NFS4 safetensors prefetching, vLLM will additionally prefetch checkpoint shards into the OS page cache.)

## Troubleshooting

### PVC Pending with `400 InvalidHeaderValue`

If `kubectl describe pvc shared-model-cache-azurefiles-ssd-v2` reports `RESPONSE 400: InvalidHeaderValue`, verify that:
1. `storageSize` is set in `cacheProfiles` (at least `32Gi` for Provisioned v2 or `100Gi` for Provisioned v1; use `4Ti` for `2048 MiB/s` or `10Ti` for `5120 MiB/s` on Provisioned v2).
2. `provisionedBandwidth` does not exceed 5× the recommended throughput for `storageSize`.
3. `provisionedIops` does not exceed 5× the recommended IOPS for `storageSize`. For example, `32Gi` allows at most `15,160` IOPS, so reducing bandwidth alone won't make `20000` IOPS valid. Lower the IOPS or omit the override in a new StorageClass and point the cache profile to it.

If an undersized `Pending` PVC was already created before you updated `storageSize`, updating `cacheProfiles` will not resize the existing claim—KubeAI only creates the PVC from the current `cacheProfiles` values when it does not exist. To recover a **Pending** claim:

```bash
# In the affected Model's namespace, identify the loader and check its PVC.
kubectl get jobs -o custom-columns='JOB:.metadata.name,OWNER:.metadata.ownerReferences[*].name,CLAIMS:.spec.template.spec.volumes[*].persistentVolumeClaim.claimName'
kubectl describe pvc shared-model-cache-azurefiles-ssd-v2
```

Stop if the claim is bound, other workloads use it, or you cannot identify the affected Model's loader. Replace `LOADER_JOB_NAME` with the verified Job name. Remove only that Job and recheck the claim before deleting it.

```bash
kubectl delete job LOADER_JOB_NAME --cascade=foreground &&
  [ "$(kubectl get pvc shared-model-cache-azurefiles-ssd-v2 -o jsonpath='{.status.phase}')" = Pending ] &&
  kubectl delete pvc shared-model-cache-azurefiles-ssd-v2
```

> **Warning:** Do not delete a `Bound` cache PVC. With `reclaimPolicy: Retain`, the PV and Azure share keep the weights and continue to incur charges. A replacement claim can bind to a new, empty share. Manually recover the retained volume or remove it and its share only after confirming the data is no longer needed.

### PersistentVolumes & Model Loading Job

Check the PVC and KubeAI's cache loader Job:

```bash
kubectl get pvc shared-model-cache-azurefiles-ssd-v2
kubectl get jobs
```
