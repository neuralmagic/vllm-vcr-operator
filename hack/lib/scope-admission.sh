#!/usr/bin/env bash
# scope-admission.sh narrows the shipped admission registrations to namespaces
# that carry the label vcr.opendatahub-io/admission=enabled.
#
# Sourced by hack/openshift-install.sh --admission-namespaces; kept in its own
# file so hack/admissionscope can exercise it without a cluster.
#
# Why it is not a fixed index: only a namespaced rule can be scoped this way. A
# cluster-scoped webhook (the VcrGpuCluster validator) never matches a
# namespaceSelector, so patching one there silently disables the validation it
# exists for — and a JSON patch that replaces a member the object does not have
# fails outright, which is how the previous version of this code broke the
# installer. The indexes are therefore derived from the installed object.

# scope_webhooks_to_labelled_namespaces CONFIG [COMMAND...]
#
#   CONFIG   mutatingwebhookconfiguration/<name> or validatingwebhookconfiguration/<name>
#   COMMAND  the client to use (kubectl or oc), optionally with flags
#
# Every webhook entry whose rules are all `scope: Namespaced` gets a
# namespaceSelector requiring the enabling label, and keeping the shipped
# operator-namespace exclusion. Entries with a cluster-scoped rule are left
# untouched. The label key is the one docs/openshift.md documents.
scope_webhooks_to_labelled_namespaces() {
  local cfg="$1"
  shift
  local -a client=("$@")
  if [[ ${#client[@]} -eq 0 ]]; then
    echo "scope_webhooks_to_labelled_namespaces: no client command given" >&2
    return 2
  fi

  local indexes index patch
  # A webhook is namespaced when it declares at least one rule and every rule
  # says so. An unset scope means "*" (both), which is not scoped here: extending
  # a wildcard rule to namespaces only would be a guess about intent.
  indexes="$("${client[@]}" get "$cfg" -o json |
    "${YQ:-yq}" eval '.webhooks | to_entries
      | .[] | select(.value.rules | length > 0)
      | select([.value.rules[].scope] | all_c(. == "Namespaced"))
      | .key' -)"

  if [[ -z "$indexes" ]]; then
    echo "  $cfg: no namespaced webhook to scope"
    return 0
  fi

  while read -r index; do
    [[ -n "$index" ]] || continue
    patch="[{\"op\":\"add\",\"path\":\"/webhooks/${index}/namespaceSelector\",\"value\":{\"matchExpressions\":[{\"key\":\"${ADMISSION_LABEL_KEY}\",\"operator\":\"In\",\"values\":[\"enabled\"]},{\"key\":\"kubernetes.io/metadata.name\",\"operator\":\"NotIn\",\"values\":[\"${OPERATOR_NAMESPACE}\"]}]}}]"
    "${client[@]}" patch "$cfg" --type=json -p "$patch" >/dev/null
    echo "  $cfg: webhooks/$index scoped to ${ADMISSION_LABEL_KEY}=enabled"
  done <<<"$indexes"
}
