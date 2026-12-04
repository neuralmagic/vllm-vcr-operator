#!/usr/bin/env bash
# certs.sh: the webhook serving certificate, for installs that do not have
# cert-manager.
#
# The admission registrations are HTTPS-only and fail-closed, so something has to
# serve a certificate the API server trusts: cert-manager where it exists, a
# self-signed pair here. This file is sourced by hack/install.sh and
# hack/openshift-install.sh, and hack/certgen exercises it without a cluster.
#
# Every function that talks to a cluster takes the client command as its last
# arguments, so a caller can pass `kubectl`, `oc`, or a stub.

# cert_manager_present [CLIENT...] reports whether cert-manager's CRDs are served.
cert_manager_present() {
  local -a client=("$@")
  [[ ${#client[@]} -gt 0 ]] || client=(kubectl)
  "${client[@]}" get crd certificates.cert-manager.io >/dev/null 2>&1
}

# generate_self_signed_cert DIR SERVICE NAMESPACE writes ca.crt, ca.key, tls.crt,
# tls.key and tls.csr into DIR.
#
# The SANs are the ones the API server verifies when it dials the webhook Service:
# the bare Service name, the name in its namespace, the in-cluster FQDN, and
# 127.0.0.1 so a local port-forward can be probed by hand. serverAuth is set
# because that is the extended key usage a TLS server certificate needs.
generate_self_signed_cert() {
  local dir="$1" service="$2" namespace="$3"
  [[ -n "$dir" && -n "$service" && -n "$namespace" ]] ||
    { echo "generate_self_signed_cert: DIR SERVICE NAMESPACE are required" >&2; return 2; }
  # OPENSSL lets a constrained image or a test point at a specific binary.
  local openssl_bin="${OPENSSL:-openssl}"
  command -v "$openssl_bin" >/dev/null || { echo "openssl is required to issue the serving certificate" >&2; return 2; }

  mkdir -p "$dir"
  # The CA is long-lived; the serving certificate is renewed by re-running the
  # install, because nothing here is a certificate controller.
  # The CA states its own constraints: basicConstraints and keyUsage are what a
  # strict verifier reads to decide that this certificate may sign others.
  "$openssl_bin" req -x509 -newkey rsa:2048 -nodes -days 3650 \
    -keyout "$dir/ca.key" -out "$dir/ca.crt" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -subj "/CN=vllm-vcr-operator-webhook-ca" >/dev/null 2>&1

  "$openssl_bin" req -newkey rsa:2048 -nodes \
    -keyout "$dir/tls.key" -out "$dir/tls.csr" \
    -subj "/CN=$service.$namespace.svc" >/dev/null 2>&1

  cat >"$dir/san.cnf" <<EOF
subjectAltName = DNS:$service, DNS:$service.$namespace, DNS:$service.$namespace.svc, DNS:$service.$namespace.svc.cluster.local, IP:127.0.0.1
basicConstraints = critical,CA:FALSE
extendedKeyUsage = serverAuth
keyUsage = digitalSignature, keyEncipherment
EOF

  "$openssl_bin" x509 -req -in "$dir/tls.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" \
    -CAcreateserial -days 3650 -extfile "$dir/san.cnf" -out "$dir/tls.crt" >/dev/null 2>&1
}

# ensure_serving_secret SECRET NAMESPACE DIR [CLIENT...]
#
# Creates the TLS Secret from DIR, or leaves an existing one alone — an operator
# restart during a re-install must not swap the certificate out from under a
# running manager. ca.crt is stored alongside tls.crt/tls.key so the install can
# publish the caBundle from the same object.
ensure_serving_secret() {
  local secret="$1" namespace="$2" dir="$3"
  shift 3
  local -a client=("$@")
  [[ ${#client[@]} -gt 0 ]] || client=(kubectl)

  if "${client[@]}" -n "$namespace" get secret "$secret" >/dev/null 2>&1; then
    echo "  reusing Secret $namespace/$secret"
    return 0
  fi
  "${client[@]}" -n "$namespace" create secret tls "$secret" \
    --cert="$dir/tls.crt" --key="$dir/tls.key" \
    --dry-run=client -o yaml | "${client[@]}" apply -f - >/dev/null
  "${client[@]}" -n "$namespace" patch secret "$secret" --type merge \
    -p "{\"data\":{\"ca.crt\":\"$(base64 -w0 "$dir/ca.crt")\"}}" >/dev/null
  echo "  created Secret $namespace/$secret from $dir"
}

# serving_ca_base64 SECRET NAMESPACE [CLIENT...] prints the CA of an existing
# Secret, preferring ca.crt and falling back to the certificate itself (a Secret
# created by cert-manager carries both, but ca.crt is the one that signed it).
serving_ca_base64() {
  local secret="$1" namespace="$2"
  shift 2
  local -a client=("$@")
  [[ ${#client[@]} -gt 0 ]] || client=(kubectl)

  local ca
  ca="$("${client[@]}" -n "$namespace" get secret "$secret" -o jsonpath='{.data.ca\.crt}' 2>/dev/null || true)"
  if [[ -z "$ca" ]]; then
    ca="$("${client[@]}" -n "$namespace" get secret "$secret" -o jsonpath='{.data.tls\.crt}' 2>/dev/null || true)"
  fi
  printf '%s' "$ca"
}

# publish_ca_bundle CA_BASE64 CONFIG... — sets clientConfig.caBundle on every
# webhook entry of every named configuration.
#
# Every entry needs it: the validating configuration serves two webhooks, and an
# entry with an empty caBundle makes the API server reject the objects it guards.
# The op is `add`, which creates the member when absent and replaces it when
# present, so this works whether or not the renderer already set one.
publish_ca_bundle() {
  local ca="$1"
  shift
  local -a client=(kubectl)
  [[ -n "$ca" ]] || { echo "publish_ca_bundle: an empty caBundle cannot be published" >&2; return 2; }
  [[ $# -gt 0 ]] || { echo "publish_ca_bundle: at least one configuration is required" >&2; return 2; }

  if [[ -n "${KUBE_CMD:-}" ]]; then
    read -r -a client <<<"$KUBE_CMD"
  fi

  local cfg count i ops
  for cfg in "$@"; do
    count="$("${client[@]}" get "$cfg" -o jsonpath='{.webhooks[*].name}' | wc -w)"
    if [[ "$count" -eq 0 ]]; then
      echo "publish_ca_bundle: $cfg has no webhook entries" >&2
      return 1
    fi
    ops=""
    for ((i = 0; i < count; i++)); do
      ops+="{\"op\":\"add\",\"path\":\"/webhooks/$i/clientConfig/caBundle\",\"value\":\"$ca\"},"
    done
    "${client[@]}" patch "$cfg" --type=json -p "[${ops%,}]" >/dev/null
    echo "  published caBundle on $cfg ($count entry/entries)"
  done
}
