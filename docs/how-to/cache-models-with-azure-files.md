# Cache models with Azure Files

KubeAI can manage model caches. Azure Files SSD (NFS 4.1) is supported as a pluggable backend store using the built-in AKS Azure Files CSI driver (`file.csi.azure.com`).

<br>
<img src="/diagrams/caching-shared-filesystem.excalidraw.png" width="90%"></img>

Follow the [AKS install guide](../installation/aks.md).

## 1. Create an Azure Files SSD (NFS 4.1) StorageClass

AKS includes the `file.csi.azure.com` CSI driver by default—no manual VNet mount targets or firewall rules are required.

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

> **Sizing tip:** On Azure Files Provisioned v2, independent throughput is capped at **5× the recommended throughput** for the provisioned capacity (for example, `4Ti` supports up to `2,548 MiB/s`, and `10Ti` supports up to `5,625 MiB/s`). If you prefer legacy Provisioned v1 (`Premium_LRS`), throughput scales directly with capacity (`10Ti` provides `1,125 MiB/s` and `13,240 IOPS`).

## 2. Configure KubeAI with the Azure Files Cache Profile

You can skip this step if you've already installed KubeAI using the [AKS Helm values file: values-aks.yaml](https://github.com/kubeai-project/kubeai/blob/main/charts/kubeai/values-aks.yaml).

> **Important:** Always set `storageSize` explicitly for Azure Files Premium SSD. KubeAI defaults `storageSize` to `10Gi`, which is below the `100Gi` minimum for Azure Files Premium SSD and below the capacity required for high-throughput Provisioned v2 shares.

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

This model will now be loaded directly from Azure Files SSD (NFS 4.1) on every scale-from-zero and scale-out event—with vLLM automatically detecting `NFS4` to prefetch safetensors into the OS page cache.

## Troubleshooting

### PVC Pending with `400 InvalidHeaderValue`

If `kubectl describe pvc shared-model-cache-azurefiles-ssd-v2` reports `RESPONSE 400: InvalidHeaderValue`, verify that:
1. `storageSize` is set in `cacheProfiles` (at least `100Gi` for Premium SSD, or `4Ti` for `2048 MiB/s` / `10Ti` for `5120 MiB/s` on Provisioned v2).
2. `provisionedBandwidth` does not exceed 5× the recommended throughput for `storageSize`.

### PersistentVolumes & Model Loading Job

Check the PVC and KubeAI's cache loader Job:

```bash
kubectl get pvc shared-model-cache-azurefiles-ssd-v2
kubectl get jobs
```
