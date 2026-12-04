#!/usr/bin/env bash
# select-profile.sh pins exactly one catalog profile to a namespace.
#
# A simulated workload is pinned to one recording per namespace: admission refuses a
# second VcrGpuProfile in the same namespace, and a namespace with none falls back to
# requirement-based selection. This is the step an E2E caller needs after the operator
# is installed, and it fails rather than guessing — an id that is not in the catalog is
# reported here, not at the first rejected Pod.
#
# Usage:
#   hack/select-profile.sh --namespace NS [--profile ID] [--timeout SECONDS]
#
#   --namespace NS   namespace to pin (created when absent)
#   --profile ID     catalog profile id. Optional only when the catalog offers exactly
#                    one usable profile; with several, naming one is required
#   --timeout SEC    how long to wait for resolution (default 180)
#   --print-digest   print only the resolved digest on stdout (diagnostics on stderr)
#
# Output: the resolved id, image, digest, model and topology, or a failure naming
# what the catalog does offer.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

namespace=""
profile_id=""
timeout=180
print_digest=false

usage() { sed -n '2,20p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }

while [[ $# -gt 0 ]]; do
  case "$1" in
    --namespace) namespace="${2:?--namespace needs a value}"; shift 2 ;;
    --profile) profile_id="${2:?--profile needs a value}"; shift 2 ;;
    --timeout) timeout="${2:?--timeout needs a value}"; shift 2 ;;
    --print-digest) print_digest=true; shift ;;
    -h | --help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

[[ -n "$namespace" ]] || { echo "--namespace is required" >&2; exit 2; }
for bin in kubectl yq; do
  command -v "$bin" >/dev/null || { echo "$bin is required" >&2; exit 2; }
done

# The catalog is the VcrGpuCluster's published status: image, digest, and the metadata
# document whose `id` is what a VcrGpuProfile names. An entry without a digest is one
# the reconciler could not use, and picking it would only move the failure later.
catalog="$(kubectl get vgc/default -o json 2>/dev/null |
  yq eval '.status.profiles[]? | select((.digest // "") != "") | [.image, .digest, ((.metadata // "{}") | fromjson | .id // "")] | join("\t")' -)"

if [[ -z "$catalog" ]]; then
  echo "the VcrGpuCluster publishes no usable profile, so nothing can be selected." >&2
  echo "Registered entries and their state:" >&2
  kubectl get vgc/default -o json 2>/dev/null |
    yq eval '.status.profiles[]? | "  " + .image + ": " + (.digest // "no digest") + " " + (.message // "")' - >&2 || true
  exit 1
fi

ids=()
while IFS=$'\t' read -r image digest id; do
  [[ -n "$image" ]] || continue
  if [[ -z "$id" ]]; then
    echo "warning: catalog entry $image publishes no profile id; it cannot be selected" >&2
    continue
  fi
  ids+=("$id")
done <<<"$catalog"

if [[ ${#ids[@]} -eq 0 ]]; then
  echo "no catalog entry publishes a profile id, so nothing can be selected." >&2
  exit 1
fi

if [[ -z "$profile_id" ]]; then
  if [[ ${#ids[@]} -ne 1 ]]; then
    echo "the catalog offers ${#ids[@]} profiles; name one with --profile:" >&2
    printf '  %s\n' "${ids[@]}" >&2
    exit 2
  fi
  profile_id="${ids[0]}"
  echo "selecting the only profile in the catalog: $profile_id" >&2
fi

if ! printf '%s\n' "${ids[@]}" | grep -qx -- "$profile_id"; then
  echo "profile $profile_id is not in the catalog. Available:" >&2
  printf '  %s\n' "${ids[@]}" >&2
  exit 2
fi

kubectl create namespace "$namespace" --dry-run=client -o yaml | kubectl apply -f - >/dev/null

kubectl -n "$namespace" apply -f - >/dev/null <<YAML
apiVersion: vcr.opendatahub-io/v1alpha1
kind: VcrGpuProfile
metadata:
  name: selection
spec:
  profile: ${profile_id}
YAML

# Waiting is the point: the reconciler reports an unknown id or an unusable artifact on
# this object, so a caller that skips the wait proceeds with a namespace that will
# reject every workload.
deadline=$((SECONDS + timeout))
while :; do
  ready="$(kubectl -n "$namespace" get vgp selection -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)"
  if [[ "$ready" == "True" ]]; then
    break
  fi
  if ((SECONDS >= deadline)); then
    echo "VcrGpuProfile $namespace/selection did not become Ready within ${timeout}s:" >&2
    kubectl -n "$namespace" get vgp selection -o yaml 2>&1 | sed 's/^/  /' >&2 || true
    exit 1
  fi
  sleep 2
done

resolved_id="$(kubectl -n "$namespace" get vgp selection -o jsonpath='{.status.resolved.id}')"
digest="$(kubectl -n "$namespace" get vgp selection -o jsonpath='{.status.resolved.digest}')"
image="$(kubectl -n "$namespace" get vgp selection -o jsonpath='{.status.resolved.image}')"
model="$(kubectl -n "$namespace" get vgp selection -o jsonpath='{.status.resolved.model}')"
topology="$(kubectl -n "$namespace" get vgp selection -o jsonpath='{.status.resolved.gpuType}x{.status.resolved.gpuCount}')"

if $print_digest; then
  printf '%s\n' "$digest"
fi
{
  echo "namespace: $namespace"
  echo "profile:   $resolved_id"
  echo "image:     $image"
  echo "digest:    $digest"
  echo "model:     $model ($topology)"
} >&2
