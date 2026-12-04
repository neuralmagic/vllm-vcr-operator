#!/usr/bin/env bash
# action-install.sh installs the operator and pins a profile, for the GitHub Actions in
# .github/actions/. It is the same work hack/deploy.sh and hack/select-profile.sh do,
# with the validation a CI caller needs and outputs a workflow can consume; keeping it
# here rather than inside action.yml is what lets it be exercised locally and by the
# self-test workflow.
#
# Usage:
#   hack/action-install.sh --profiles IMAGE[,IMAGE...] [flags]
#
# Required:
#   --profiles LIST            comma-separated profile image references. At least one is
#                              required: an environment with no profile advertises
#                              synthetic devices and admits nothing, which is never what
#                              a caller wants to call "installed".
#
# Optional:
#   --platform kubernetes|openshift   (default kubernetes)
#   --image-tag TAG                   operator release tag for the four images (default latest)
#   --operator-image REF, --device-plugin-image REF, --frontend-image REF,
#   --backend-image REF               per-image overrides
#   --namespace NS                    create it and pin a profile there
#   --profile ID                      catalog profile id; required only when the catalog
#                                     offers more than one
#   --node-selector SEL               nodes that advertise devices (default kubernetes.io/os=linux)
#   --devices-per-node N              (default 8)
#   --gpu-type TYPE                   (default H200)
#   --cert-manager MODE               auto|always|never (default auto)
#   --verify-only                     skip the install, only check an existing one
#   --dry-run                         render the install, apply nothing
#
# Outputs (also appended to $GITHUB_OUTPUT when set): namespace, profile-id,
# profile-digest, operator-namespace.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

platform=kubernetes
image_tag=latest
operator_image=""
device_plugin_image=""
frontend_image=""
backend_image=""
profiles=""
namespace=""
profile_id=""
node_selector="kubernetes.io/os=linux"
devices_per_node=8
gpu_type=H200
cert_mode=auto
verify_only=false
dry_run=false

usage() { sed -n '2,32p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }

while [[ $# -gt 0 ]]; do
  case "$1" in
    --profiles) profiles="${2:?--profiles needs a value}"; shift 2 ;;
    --platform) platform="${2:?--platform needs a value}"; shift 2 ;;
    --image-tag) image_tag="${2:?--image-tag needs a value}"; shift 2 ;;
    --operator-image) operator_image="${2:?}"; shift 2 ;;
    --device-plugin-image) device_plugin_image="${2:?}"; shift 2 ;;
    --frontend-image) frontend_image="${2:?}"; shift 2 ;;
    --backend-image) backend_image="${2:?}"; shift 2 ;;
    --namespace) namespace="${2:?--namespace needs a value}"; shift 2 ;;
    --profile) profile_id="${2:?--profile needs a value}"; shift 2 ;;
    --node-selector) node_selector="${2:?--node-selector needs a value}"; shift 2 ;;
    --devices-per-node) devices_per_node="${2:?}"; shift 2 ;;
    --gpu-type) gpu_type="${2:?}"; shift 2 ;;
    --cert-manager) cert_mode="${2:?}"; shift 2 ;;
    --verify-only) verify_only=true; shift ;;
    --dry-run) dry_run=true; shift ;;
    -h | --help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

die() { echo "error: $*" >&2; exit 2; }

case "$platform" in
  kubernetes | openshift) ;;
  *) die "--platform must be kubernetes or openshift, got '$platform'" ;;
esac
case "$cert_mode" in
  auto | always | never) ;;
  *) die "--cert-manager must be auto, always or never, got '$cert_mode'" ;;
esac
[[ -n "$image_tag" ]] || die "--image-tag must not be empty"

# A profile list is required, and an empty one is rejected rather than installed: the
# cluster would advertise GPUs and reject every workload that asks for one.
[[ -n "${profiles//[[:space:]]/}" ]] ||
  die "--profiles is required: supply at least one profile image reference (a comma-separated list)"
IFS=',' read -r -a profile_images <<<"$profiles"
for image in "${profile_images[@]}"; do
  image="${image#"${image%%[![:space:]]*}"}"
  image="${image%"${image##*[![:space:]]}"}"
  [[ -n "$image" ]] || die "--profiles contains an empty entry"
done

operator_namespace=vllm-vcr-operator-system
for bin in kubectl yq; do
  command -v "$bin" >/dev/null || die "$bin is required on the runner"
done

# The four images come from one release tag unless a caller overrides them; that is what
# makes "pull the latest images" the default without hiding which release ran.
: "${operator_image:=ghcr.io/neuralmagic/vllm-vcr-operator:$image_tag}"
: "${device_plugin_image:=ghcr.io/neuralmagic/vllm-vcr-device-plugin:$image_tag}"
: "${frontend_image:=ghcr.io/neuralmagic/vllm-vcr-frontend:$image_tag}"
: "${backend_image:=ghcr.io/neuralmagic/vllm-vcr:0.2.5-vllm0.33}"
echo "images: $operator_image $device_plugin_image $frontend_image $backend_image"

set_output() {
  local name="$1" value="$2"
  echo "$name=$value"
  if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
    printf '%s=%s\n' "$name" "$value" >>"$GITHUB_OUTPUT"
  fi
}

if [[ "$platform" == openshift ]]; then
  # The device plugin mounts kubelet's socket directory, which restricted-v2 refuses;
  # this is the binding `oc adm policy add-scc-to-user privileged` creates, expressed
  # with kubectl so the runner does not need the oc CLI.
  echo "binding SCC privileged to ServiceAccount $operator_namespace:vllm-vcr-device-plugin"
  kubectl create clusterrolebinding vllm-vcr-device-plugin-privileged-scc \
    --clusterrole=system:openshift:scc:privileged \
    --serviceaccount="$operator_namespace:vllm-vcr-device-plugin" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
fi

if [[ "$verify_only" == false ]]; then
  deploy_args=(
    --operator-image "$operator_image"
    --device-plugin-image "$device_plugin_image"
    --frontend-image "$frontend_image"
    --backend-image "$backend_image"
    --node-selector "$node_selector"
    --devices-per-node "$devices_per_node"
    --gpu-type "$gpu_type"
  )
  for image in "${profile_images[@]}"; do
    deploy_args+=(--profile-image "${image//[[:space:]]/}")
  done
  case "$cert_mode" in
    always) deploy_args+=(--cert-manager) ;;
    never) deploy_args+=(--no-cert-manager) ;;
  esac
  [[ "$dry_run" == true ]] && deploy_args+=(--dry-run)

  "$ROOT/hack/deploy.sh" "${deploy_args[@]}"

  if [[ "$dry_run" == true ]]; then
    echo "dry run: nothing was applied, so there is nothing to verify"
    exit 0
  fi
fi

# The install is only as good as what it left behind: check the things a caller depends
# on, so a green step means admission can work rather than that the apply did not fail.
echo "verifying the installation"
failures=0
check() {
  local what="$1" got="$2"
  if [[ -n "$got" && "$got" != "null" ]]; then
    echo "  ok: $what"
  else
    echo "  FAIL: $what" >&2
    failures=$((failures + 1))
  fi
}

ready="$(kubectl -n "$operator_namespace" get deploy vllm-vcr-operator-controller-manager \
  -o jsonpath='{.status.readyReplicas}' 2>/dev/null || true)"
[[ "${ready:-0}" -ge 1 ]] 2>/dev/null && ready="readyReplicas=$ready" || ready=""
check "manager has a ready replica" "$ready"

for cfg in mutatingwebhookconfiguration/vllm-vcr-operator-mutating-webhook \
  validatingwebhookconfiguration/vllm-vcr-operator-validating-webhook; do
  ca="$(kubectl get "$cfg" -o json 2>/dev/null |
    yq eval '[.webhooks[] | (.clientConfig.caBundle // "") | length] | min' - || true)"
  [[ "${ca:-0}" -gt 0 ]] 2>/dev/null && ca="caBundle=$ca" || ca=""
  check "$cfg has a caBundle on every entry" "$ca"
done

capacity="$(kubectl get nodes -o json 2>/dev/null |
  yq eval '.items[] | .status.capacity["nvidia.com/gpu"] // "0"' - 2>/dev/null |
  awk '{total += $1} END {print total + 0}')"
[[ "${capacity:-0}" -gt 0 ]] 2>/dev/null && capacity="devices=$capacity" || capacity=""
check "nodes advertise synthetic devices" "$capacity"

env_ready="$(kubectl get vgc/default -o json 2>/dev/null |
  yq eval '.status.conditions[]? | select(.type == "Ready") | .status' - || true)"
[[ "$env_ready" == "True" ]] && env_ready="ready" || env_ready=""
check "VcrGpuCluster is Ready" "$env_ready"

# Every registered profile must have resolved, otherwise the catalog holds something no
# workload can use.
unusable="$(kubectl get vgc/default -o json 2>/dev/null |
  yq eval '.status.profiles[]? | select((.digest // "") == "") | .image + ": " + (.message // "no digest")' - || true)"
if [[ -n "$unusable" ]]; then
  echo "  FAIL: the catalog has profiles that did not resolve:" >&2
  printf '    %s\n' "$unusable" >&2
  failures=$((failures + 1))
else
  echo "  ok: every catalog profile resolved to a digest"
fi

if [[ "$failures" -gt 0 ]]; then
  echo "the installation is not usable ($failures check(s) failed)" >&2
  exit 1
fi

set_output "operator-namespace" "$operator_namespace"

if [[ -n "$namespace" ]]; then
  [[ "$dry_run" == true ]] && { echo "dry run: skipping the namespace selection"; exit 0; }
  select_args=(--namespace "$namespace")
  [[ -n "$profile_id" ]] && select_args+=(--profile "$profile_id")
  digest="$("$ROOT/hack/select-profile.sh" "${select_args[@]}" --print-digest)"
  resolved_id="$(kubectl -n "$namespace" get vgp selection -o jsonpath='{.status.resolved.id}')"
  set_output "namespace" "$namespace"
  set_output "profile-id" "$resolved_id"
  set_output "profile-digest" "$digest"
fi
