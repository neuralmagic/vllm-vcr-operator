#!/usr/bin/env bash
# deploy.sh installs the operator and proves it can admit one workload.
#
# Generic to Kubernetes, with two OpenShift differences handled here rather than in the
# operator:
#
#   1. The device plugin runs privileged (it serves the kubelet device-plugin socket and
#      reads host GPU state), so OpenShift needs the privileged SCC bound to its
#      ServiceAccount. Plain Kubernetes has no SCC; its Pod Security Admission level is
#      already set by install.sh.
#   2. OpenShift issues its own serving certificates for the API, nothing else. The webhook
#      serving certificate comes from cert-manager where it is installed, and is generated
#      self-signed otherwise: hack/install.sh detects which, and --cert-manager /
#      --no-cert-manager force one path.
#
# Everything else — CRDs, RBAC, manager, webhook registrations, the VcrGpuCluster, the
# namespaced VcrGpuProfile, admission and the simulated workload — is the same API on both.
#
# Why this exists next to install.sh: install.sh takes images from a kustomize overlay, but
# the images the operator actually runs come from the manager's VCR_*_IMAGE environment
# variables, whose defaults are placeholders. Pointing only the manager image at a real
# registry leaves the device plugin pulling a reference that does not exist, which shows up
# as DevicePluginReady=False and every workload rejected. This script writes that overlay.
#
# Usage:
#   hack/deploy.sh [--operator-image REF] [--device-plugin-image REF]
#                  [--frontend-image REF] [--backend-image REF]
#                  [--namespace NS] [--profile-image REF] [--workload-namespace NS]
#                  [--smoke-workload] [--skip-scc] [--cert-manager|--no-cert-manager]
#                  [--dry-run]
#
#   --profile-image REF       register one profile in the VcrGpuCluster; repeat for
#                             several (optional here: a cluster with no profile
#                             advertises devices and admits nothing)
#   --node-selector SEL       nodes that advertise synthetic devices, as
#                             key=value[,key=value] (default: kubernetes.io/os=linux)
#   --devices-per-node N      synthetic devices per simulation node (default: 8)
#   --gpu-type TYPE           accelerator type recorded in the profile (default: H200)
#   --smoke-workload          deploy a GPU-requesting modelserver and wait for it to be Ready
#   --dry-run                 render everything, apply nothing
#
# Requires: kubectl, kustomize (or kubectl kustomize), and oc on OpenShift.
#
# Environment:
#   VCR_RELEASE_TAG         release tag the operator images are published under
#                           (default: v0.3.1). A v* tag push publishes all four.
#   VCR_OPERATOR_IMAGE, VCR_DEVICE_PLUGIN_IMAGE, VCR_FRONTEND_IMAGE
#                           override one image; the simulator always comes from the
#                           pinned upstream release (hack/vllm-vcr-pin.env).
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
namespace="vllm-vcr-operator-system"
workload_namespace="vllm-vcr-simulated"
profile_images=()
node_selector="kubernetes.io/os=linux"
devices_per_node=8
gpu_type=H200
smoke=false
skip_scc=false
cert_manager_args=()
dry_run=false

vcr_release_tag=${VCR_RELEASE_TAG:-v0.3.1}
operator_image=${VCR_OPERATOR_IMAGE:-ghcr.io/neuralmagic/vllm-vcr-operator:$vcr_release_tag}
device_plugin_image=${VCR_DEVICE_PLUGIN_IMAGE:-ghcr.io/neuralmagic/vllm-vcr-device-plugin:$vcr_release_tag}
frontend_image=${VCR_FRONTEND_IMAGE:-ghcr.io/neuralmagic/vllm-vcr-frontend:$vcr_release_tag}
backend_image=${VCR_BACKEND_IMAGE:-ghcr.io/neuralmagic/vllm-vcr:0.2.5-vllm0.33}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --operator-image) operator_image="${2:?}"; shift 2 ;;
    --device-plugin-image) device_plugin_image="${2:?}"; shift 2 ;;
    --frontend-image) frontend_image="${2:?}"; shift 2 ;;
    --backend-image) backend_image="${2:?}"; shift 2 ;;
    --namespace) namespace="${2:?}"; shift 2 ;;
    --profile-image) profile_images+=("${2:?}"); shift 2 ;;
    --node-selector) node_selector="${2:?}"; shift 2 ;;
    --devices-per-node) devices_per_node="${2:?}"; shift 2 ;;
    --gpu-type) gpu_type="${2:?}"; shift 2 ;;
    --workload-namespace) workload_namespace="${2:?}"; shift 2 ;;
    --smoke-workload) smoke=true; shift ;;
    --skip-scc) skip_scc=true; shift ;;
    --no-cert-manager) cert_manager_args=(--no-cert-manager); shift ;;
    --cert-manager) cert_manager_args=(--cert-manager); shift ;;
    --dry-run) dry_run=true; shift ;;
    -h|--help) sed -n '2,40p' "${BASH_SOURCE[0]}"; exit 0 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

# is_openshift is the only platform branch in this script. Everything else it applies is the
# same on OpenShift and on vanilla Kubernetes.
is_openshift() {
  command -v oc >/dev/null 2>&1 && oc get clusterversion version >/dev/null 2>&1
}

if is_openshift; then
  platform="OpenShift"
else
  platform="Kubernetes"
fi
echo "platform: $platform"

# The overlay carries both the manager image and the three images the operator injects.
overlay=$(mktemp -d)
trap 'rm -rf "$overlay"' EXIT
cat >"$overlay/kustomization.yaml" <<YAML
resources:
  - ${repo_root}/config/default
images:
  - name: quay.io/opendatahub/vllm-vcr-operator
    newName: ${operator_image%%:*}
    newTag: ${operator_image##*:}
patches:
  - target:
      kind: Deployment
      name: vllm-vcr-operator-controller-manager
    patch: |-
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: vllm-vcr-operator-controller-manager
      spec:
        template:
          spec:
            containers:
              - name: manager
                env:
                  - {name: VCR_DEVICE_PLUGIN_IMAGE, value: "${device_plugin_image}"}
                  - {name: VCR_FRONTEND_IMAGE, value: "${frontend_image}"}
                  - {name: VCR_BACKEND_IMAGE, value: "${backend_image}"}
YAML
# Kustomize refuses a kustomization outside its root, so stage it inside the repo.
staged="${repo_root}/.deploy-overlay"
rm -rf "$staged"
cp -r "$overlay" "$staged"
sed -i "s|${repo_root}/config/default|../config/default|" "$staged/kustomization.yaml"
trap 'rm -rf "$overlay" "$staged"' EXIT

if $dry_run; then
  kubectl kustomize "$staged" >/dev/null
  echo "overlay renders; nothing applied (would install on $platform)"
  exit 0
fi

"$repo_root/hack/install.sh" --overlay "$staged" "${cert_manager_args[@]}"

# OpenShift only: the device plugin needs the privileged SCC to reach the kubelet socket.
# Vanilla Kubernetes has no SCC; Pod Security Admission levels are set by install.sh.
if is_openshift && ! $skip_scc; then
  sa="${namespace}:vllm-vcr-device-plugin"
  echo "binding SCC privileged to ServiceAccount ${sa}"
  oc adm policy add-scc-to-user privileged -z vllm-vcr-device-plugin -n "$namespace" >/dev/null
fi

# One cluster-scoped configuration. Without a profile it advertises GPUs and admits nothing.
# The selector arrives as key=value[,key=value] so one flag carries a whole
# nodeSelector without a YAML file.
selector_yaml=""
IFS=',' read -r -a selector_pairs <<<"$node_selector"
for pair in "${selector_pairs[@]}"; do
  [[ -n "$pair" ]] || continue
  key="${pair%%=*}"
  value="${pair#*=}"
  if [[ -z "$key" || "$value" == "$pair" ]]; then
    echo "--node-selector expects key=value[,key=value]; got $node_selector" >&2
    exit 2
  fi
  selector_yaml+="      ${key}: \"${value}\""$'\n'
done

profiles_yaml=""
if [[ ${#profile_images[@]} -gt 0 ]]; then
  profiles_yaml="  profiles:"$'\n'
  for image in "${profile_images[@]}"; do
    profiles_yaml+="    - image: ${image}"$'\n'
  done
fi

kubectl apply -f - <<YAML
apiVersion: vcr.opendatahub-io/v1alpha1
kind: VcrGpuCluster
metadata:
  name: default
spec:
  simulationNodes:
    nodeSelector:
$(printf '%s' "$selector_yaml")
  devicesPerNode: ${devices_per_node}
  gpuType: ${gpu_type}
$(printf '%s' "$profiles_yaml")
  runtime:
    frontend:
      requests: {cpu: "500m", memory: 1Gi}
      limits:   {cpu: "1", memory: 2Gi}
    backend:
      requests: {cpu: "750m", memory: 2Gi}
      limits:   {cpu: "1500m", memory: 3Gi}
    provisioner:
      requests: {cpu: 50m, memory: 64Mi}
      limits:   {cpu: 100m, memory: 128Mi}
YAML

echo "waiting for the VcrGpuCluster to publish its catalog"
kubectl wait --for=condition=Ready vgc/default --timeout=300s

# Ready does not mean the catalog is usable: profile resolution runs per profile, so
# an environment can be Ready while an image that does not resolve leaves a catalog
# entry without a digest — and admission then rejects workloads one at a time with
# that registry error. Wait for the digests, and fail here with the registry's own
# message when one profile cannot be used at all.
deadline=$((SECONDS + 180))
while :; do
  unusable=""
  pending=""
  while IFS=$'\t' read -r image digest message; do
    [[ -n "$image" ]] || continue
    if [[ -n "$message" ]]; then
      unusable+="  $image: $message"$'\n'
    elif [[ -z "$digest" ]]; then
      pending+="$image "
    fi
  done < <(kubectl get vgc/default -o json 2>/dev/null |
    yq eval '.status.profiles[]? | [.image, (.digest // ""), (.message // "")] | join("\t")' -)
  if [[ -n "$unusable" ]]; then
    echo "the VcrGpuCluster has a profile it cannot use:" >&2
    printf '%s' "$unusable" >&2
    exit 1
  fi
  [[ -z "$pending" ]] && break
  if ((SECONDS >= deadline)); then
    echo "profiles still have no resolved digest after 180s: $pending" >&2
    exit 1
  fi
  sleep 2
done

if ! $smoke; then
  echo "installed. Add --profile-image REF --smoke-workload to admit a workload end to end."
  exit 0
fi

[[ ${#profile_images[@]} -gt 0 ]] || { echo "--smoke-workload needs --profile-image" >&2; exit 2; }
kubectl create namespace "$workload_namespace" --dry-run=client -o yaml | kubectl apply -f -
kubectl -n "$workload_namespace" apply -f "$repo_root/config/samples/llmd-modelserver-serviceaccount.yaml"
# The sample asks for a context longer than the recorded per-step budget; the profile is a
# measurement and does not move, so the workload is fitted to it.
sed 's/--max-model-len=32768/--max-model-len=8192/' \
  "$repo_root/config/samples/llmd-modelserver-deployment.yaml" |
  kubectl -n "$workload_namespace" apply -f -

kubectl -n "$workload_namespace" rollout status deploy/mock-prefix-cache --timeout=900s
kubectl -n "$workload_namespace" get pods \
  -o custom-columns='NAME:.metadata.name,READY:.status.containerStatuses[*].ready,PROFILE:.metadata.annotations.vcr\.opendatahub-io/profile'
