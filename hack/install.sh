#!/usr/bin/env bash
# install.sh installs the vllm-vcr-operator into the current kubeconfig cluster.
#
# The webhook registrations are fail-closed, so they are applied only after the
# manager (and therefore the webhook Service) is available: a fail-closed webhook
# with no backend would reject Pod creation cluster-wide.
#
# The admission registrations are HTTPS-only, so something must serve a
# certificate the API server trusts. cert-manager is used when its CRDs are served,
# and a self-signed pair is generated otherwise — this operator is a test harness,
# and requiring cert-manager in every kind cluster and CI job would be a dependency
# with no security benefit there. Neither path changes what the certificate is:
# both must name the webhook Service's DNS names.
#
# Usage:
#   hack/install.sh [--overlay DIR] [--with-sample] [--cert-manager|--no-cert-manager]
#                   [--dry-run]
#
#   --overlay DIR      kustomization to apply (default: config/default)
#   --with-sample      also apply config/samples after the operator is ready
#   --cert-manager     require cert-manager; fail when its CRDs are absent
#   --no-cert-manager  never install cert-manager objects: reuse the webhook Secret
#                      when it exists, otherwise generate a self-signed CA and
#                      serving certificate and publish their caBundle
#   --dry-run          print the two apply phases instead of applying them
#
# Without either certificate flag the mode is detected: cert-manager when its CRDs
# are served, self-signed otherwise.
#
# Requires: kubectl, yq (mikefarah v4), kustomize or `kubectl kustomize`, and
# openssl for the self-signed path.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# shellcheck source=hack/lib/certs.sh
source "$ROOT/hack/lib/certs.sh"

# Fixed by the manifests: the CRD, RBAC, and webhook registrations are rendered for
# this namespace, and the certificate SANs name this Service.
operator_namespace="vllm-vcr-operator-system"
webhook_service="vllm-vcr-operator-webhook-service"
cert_secret="vllm-vcr-operator-webhook-server-cert"

overlay="config/default"
with_sample=false
cert_mode=auto
dry_run=false

usage() {
  sed -n '2,30p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --overlay)
      overlay="${2:?--overlay needs a directory}"
      shift 2
      ;;
    --with-sample)
      with_sample=true
      shift
      ;;
    --cert-manager)
      cert_mode=cert-manager
      shift
      ;;
    --no-cert-manager)
      cert_mode=self-signed
      shift
      ;;
    --dry-run)
      dry_run=true
      shift
      ;;
    -h | --help)
      usage
      exit 0
      ;;
    *)
      echo "unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

for bin in kubectl yq; do
  command -v "$bin" >/dev/null || {
    echo "$bin is required" >&2
    exit 2
  }
done

if [[ -n "${KUSTOMIZE:-}" ]]; then
  build_cmd=("$KUSTOMIZE" build)
elif command -v kustomize >/dev/null; then
  build_cmd=(kustomize build)
else
  build_cmd=(kubectl kustomize)
fi

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

echo "building $overlay"
"${build_cmd[@]}" "$overlay" >"$workdir/raw.yaml"

# Phase 1: everything except the fail-closed admission registrations.
yq ea 'select(.kind != "MutatingWebhookConfiguration" and .kind != "ValidatingWebhookConfiguration")' \
  "$workdir/raw.yaml" >"$workdir/core.yaml"
# Phase 2: the registrations themselves.
yq ea 'select(.kind == "MutatingWebhookConfiguration" or .kind == "ValidatingWebhookConfiguration")' \
  "$workdir/raw.yaml" >"$workdir/webhooks.yaml"

cert_manager_detected=false
if cert_manager_present kubectl; then
  cert_manager_detected=true
fi

case "$cert_mode" in
  auto)
    if [[ "$cert_manager_detected" == true ]]; then
      resolved_cert_mode=cert-manager
    else
      resolved_cert_mode=self-signed
    fi
    echo "webhook certificate: $resolved_cert_mode (detected: cert-manager $([[ "$cert_manager_detected" == true ]] && echo present || echo absent))"
    ;;
  cert-manager)
    if [[ "$cert_manager_detected" != true && "$dry_run" == false ]]; then
      echo "cert-manager was requested, but certificates.cert-manager.io is not served." >&2
      echo "Install cert-manager, or drop --cert-manager to generate a self-signed certificate." >&2
      exit 1
    fi
    resolved_cert_mode=cert-manager
    echo "webhook certificate: cert-manager (requested)"
    ;;
  self-signed)
    resolved_cert_mode=self-signed
    echo "webhook certificate: self-signed (requested)"
    ;;
esac

if [[ "$resolved_cert_mode" == self-signed ]]; then
  # cert-manager objects cannot be applied without cert-manager: the API server
  # would reject the unknown kinds and no `{cert-manager.io/inject-ca-from}`
  # annotation would fill the caBundle anyway.
  echo "omitting cert-manager objects"
  yq ea 'select(.kind != "Certificate" and .kind != "Issuer")' \
    "$workdir/core.yaml" >"$workdir/core.yaml.tmp"
  mv "$workdir/core.yaml.tmp" "$workdir/core.yaml"
fi

if [[ "$dry_run" == true ]]; then
  echo "--- phase 1: namespace, CRD, RBAC, certificates, manager ---"
  cat "$workdir/core.yaml"
  echo "--- phase 2: webhook registrations (after the manager is Available) ---"
  cat "$workdir/webhooks.yaml"
  exit 0
fi

if [[ "$resolved_cert_mode" == self-signed ]]; then
  echo "phase 0: namespace and webhook serving certificate"
  # The Secret has to exist before the manager starts: the Deployment mounts it, so
  # a missing certificate is a CrashLoopBackOff rather than a warning.
  yq ea 'select(.kind == "Namespace")' "$workdir/core.yaml" | kubectl apply -f -
  generate_self_signed_cert "$workdir/tls" "$webhook_service" "$operator_namespace"
  ensure_serving_secret "$cert_secret" "$operator_namespace" "$workdir/tls" kubectl
fi

echo "phase 1: applying namespace, CRD, RBAC, certificates, and manager"
kubectl apply -f "$workdir/core.yaml"

echo "waiting for the VcrGpuCluster CRD"
kubectl wait --for=condition=Established --timeout=60s \
  crd/vcrgpuclusters.vcr.opendatahub-io

echo "waiting for the operator manager rollout"
if ! kubectl -n "$operator_namespace" rollout status \
  deployment/vllm-vcr-operator-controller-manager --timeout=180s; then
  echo "the manager did not become ready; the webhook registrations were NOT applied." >&2
  echo "Inspect: kubectl -n $operator_namespace describe deploy/vllm-vcr-operator-controller-manager" >&2
  echo "(a missing webhook certificate Secret is the usual cause)" >&2
  exit 1
fi

echo "phase 2: applying the fail-closed webhook registrations"
kubectl apply -f "$workdir/webhooks.yaml"

if [[ "$resolved_cert_mode" == self-signed ]]; then
  # Nothing fills caBundle without cert-manager, so publish the CA of the Secret
  # the manager actually serves.
  ca="$(serving_ca_base64 "$cert_secret" "$operator_namespace" kubectl)"
  if [[ -z "$ca" ]]; then
    echo "cannot read ca.crt/tls.crt from Secret $operator_namespace/$cert_secret:" >&2
    echo "set caBundle on both webhook configurations manually (see config/README.md)" >&2
    exit 1
  fi
  KUBE_CMD=kubectl publish_ca_bundle "$ca" \
    mutatingwebhookconfiguration/vllm-vcr-operator-mutating-webhook \
    validatingwebhookconfiguration/vllm-vcr-operator-validating-webhook
fi

if [[ "$with_sample" == true ]]; then
  echo "applying the sample VcrGpuCluster and modelserver"
  kubectl apply -k config/samples
  echo "the sample modelserver stays Pending until a node carries the"
  echo "vcr.opendatahub-io/simulation=true label selected by the environment."
else
  echo "next: apply a VcrGpuCluster, for example"
  echo "  kubectl apply -k config/samples"
fi
