// Package admissionscope tests hack/lib/scope-admission.sh, the helper
// hack/openshift-install.sh uses to narrow admission to labelled namespaces.
//
// The helper runs against a client command, so the test supplies a stub client
// that serves the shipped webhook configurations and records the JSON patches.
// The patches are then applied with the same JSON-patch library the API server
// uses, which is what turns "the installer aborted on a missing path" and
// "the cluster-scoped validator was silently narrowed" into test failures
// instead of install-time surprises.
package admissionscope

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"sigs.k8s.io/yaml"
)

const (
	operatorNamespace = "vllm-vcr-operator-system"
	admissionLabelKey = "vcr.opendatahub-io/admission"

	mutatingConfig   = "mutatingwebhookconfiguration/vllm-vcr-operator-mutating-webhook"
	validatingConfig = "validatingwebhookconfiguration/vllm-vcr-operator-validating-webhook"
)

// webhookConf is the subset of a webhook registration the helper touches.
type webhookConf struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Webhooks []struct {
		Name              string          `json:"name"`
		NamespaceSelector json.RawMessage `json:"namespaceSelector,omitempty"`
		Rules             []struct {
			Scope string `json:"scope"`
		} `json:"rules"`
	} `json:"webhooks"`
}

// shippedConfigurations reads the registrations the repository installs, as the
// renderer would emit them, keyed by "kind/name".
func shippedConfigurations(t *testing.T) map[string]*webhookConf {
	t.Helper()
	dir := filepath.Join("..", "..", "config", "webhook")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	found := map[string]*webhookConf{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		conf := &webhookConf{}
		if err := yaml.Unmarshal(raw, conf); err != nil {
			t.Fatalf("decode %s: %v", entry.Name(), err)
		}
		if conf.Kind != "MutatingWebhookConfiguration" && conf.Kind != "ValidatingWebhookConfiguration" {
			continue
		}
		key := strings.ToLower(conf.Kind) + "/" + conf.Metadata.Name
		found[key] = conf
	}
	for _, key := range []string{mutatingConfig, validatingConfig} {
		if found[key] == nil {
			t.Fatalf("the shipped manifests do not contain %s (found: %v)", key, keysOf(found))
		}
	}
	return found
}

// stubClient writes a client command that answers `get CONFIG -o json` with the
// fixture and records every `patch` invocation in patches.log as
// "CONFIG<TAB>PATCH".
func stubClient(t *testing.T, fixtures map[string]*webhookConf) string {
	t.Helper()
	dir := t.TempDir()
	for key, conf := range fixtures {
		raw, err := json.Marshal(conf)
		if err != nil {
			t.Fatalf("encode %s: %v", key, err)
		}
		name := strings.ReplaceAll(key, "/", "-") + ".json"
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
	}

	script := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
fixture_dir=%q
log=%q
case "$1" in
  get)
    cfg="$2"
    cat "$fixture_dir/$(printf '%%s' "$cfg" | tr '/' '-').json"
    ;;
  patch)
    cfg="$2"
    shift
    patch=""
    while [[ $# -gt 0 ]]; do
      case "$1" in
        -p) patch="$2"; shift 2 ;;
        *) shift ;;
      esac
    done
    [[ -n "$patch" ]] || { echo "stub: patch without -p" >&2; exit 2; }
    printf '%%s\t%%s\n' "$cfg" "$patch" >>"$log"
    ;;
  *)
    echo "stub: unexpected command $1" >&2
    exit 2
    ;;
esac
`, dir, filepath.Join(dir, "patches.log"))
	bin := filepath.Join(dir, "kubectl")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub client: %v", err)
	}
	return bin
}

// runScopeHelper sources the shipped helper and applies it to one config, exactly
// as hack/openshift-install.sh calls it.
func runScopeHelper(t *testing.T, client, cfg string) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not available")
	}
	helper, err := filepath.Abs(filepath.Join("..", "lib", "scope-admission.sh"))
	if err != nil {
		t.Fatalf("resolve helper path: %v", err)
	}
	command := fmt.Sprintf(
		`source %q && ADMISSION_LABEL_KEY=%q OPERATOR_NAMESPACE=%q `+
			`scope_webhooks_to_labelled_namespaces %q %q`,
		helper, admissionLabelKey, operatorNamespace, cfg, client)
	out, err := exec.Command(bash, "-c", command).CombinedOutput()
	if err != nil {
		t.Fatalf("scope helper failed for %s: %v\n%s", cfg, err, out)
	}
}

// recordedPatches returns the patches the stub client received, keyed by config.
func recordedPatches(t *testing.T, client string) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(client), "patches.log"))
	if os.IsNotExist(err) {
		return map[string][]string{}
	}
	if err != nil {
		t.Fatalf("read patches log: %v", err)
	}
	patches := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			t.Fatalf("malformed patches log line %q", line)
		}
		patches[parts[0]] = append(patches[parts[0]], parts[1])
	}
	return patches
}

// applyPatches applies the recorded patches to the configuration and returns the
// resulting object, failing when a patch does not apply. This is the assertion
// the bug this test exists for needed: the installer's `replace` on a member the
// object does not have is an API-server error, so the patch must apply.
func applyPatches(t *testing.T, conf *webhookConf, patches []string) *webhookConf {
	t.Helper()
	raw, err := json.Marshal(conf)
	if err != nil {
		t.Fatalf("encode configuration: %v", err)
	}
	for _, patch := range patches {
		decoded, err := jsonpatch.DecodePatch([]byte(patch))
		if err != nil {
			t.Fatalf("decode patch %s: %v", patch, err)
		}
		raw, err = decoded.Apply(raw)
		if err != nil {
			t.Fatalf("patch does not apply to %s: %v\npatch: %s", conf.Metadata.Name, err, patch)
		}
	}
	patched := &webhookConf{}
	if err := json.Unmarshal(raw, patched); err != nil {
		t.Fatalf("decode patched configuration: %v", err)
	}
	return patched
}

// selectorExpressions returns the matchExpressions of a webhook entry.
// hasSelector reports whether an entry carries a selector. An absent member and an
// explicit null decode alike: the fixture round-trips through JSON, where a
// selector that the object never had comes back as null.
func hasSelector(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null"
}

func selectorExpressions(t *testing.T, raw json.RawMessage) []struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values"`
} {
	t.Helper()
	if !hasSelector(raw) {
		return nil
	}
	var selector struct {
		MatchExpressions []struct {
			Key      string   `json:"key"`
			Operator string   `json:"operator"`
			Values   []string `json:"values"`
		} `json:"matchExpressions"`
	}
	if err := json.Unmarshal(raw, &selector); err != nil {
		t.Fatalf("decode namespaceSelector: %v", err)
	}
	return selector.MatchExpressions
}

// requireSelector asserts one expression with the given key/operator/values.
func requireSelector(t *testing.T, expressions []struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values"`
}, key, operator string, values ...string) {
	t.Helper()
	for _, expression := range expressions {
		if expression.Key != key || expression.Operator != operator {
			continue
		}
		got := append([]string(nil), expression.Values...)
		want := append([]string(nil), values...)
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, ",") == strings.Join(want, ",") {
			return
		}
		t.Fatalf("%s %s selector values = %v, want %v", key, operator, got, want)
	}
	t.Fatalf("namespaceSelector has no %s %s expression (got %+v)", key, operator, expressions)
}

// TestPodMutatorIsScopedToLabelledNamespaces asserts the Pod webhook keeps the
// shipped operator-namespace exclusion and gains the enabling label requirement.
func TestPodMutatorIsScopedToLabelledNamespaces(t *testing.T) {
	fixtures := shippedConfigurations(t)
	client := stubClient(t, fixtures)

	runScopeHelper(t, client, mutatingConfig)

	patches := recordedPatches(t, client)[mutatingConfig]
	if len(patches) != 1 {
		t.Fatalf("%d patches applied to %s, want exactly one", len(patches), mutatingConfig)
	}
	patched := applyPatches(t, fixtures[mutatingConfig], patches)
	expressions := selectorExpressions(t, patched.Webhooks[0].NamespaceSelector)
	requireSelector(t, expressions, admissionLabelKey, "In", "enabled")
	requireSelector(t, expressions, "kubernetes.io/metadata.name", "NotIn", operatorNamespace)
}

// TestClusterScopedValidatorIsNotScoped is the regression test for the defect
// this helper replaced: the installer patched /webhooks/0 of the validating
// configuration, which is the cluster-scoped VcrGpuCluster validator.
//
// Patching a member the object does not have fails outright, and even an
// applied selector would disable the validator, because a namespaceSelector
// never matches a cluster-scoped resource.
func TestClusterScopedValidatorIsNotScoped(t *testing.T) {
	fixtures := shippedConfigurations(t)
	conf := fixtures[validatingConfig]
	if len(conf.Webhooks) < 2 {
		t.Fatalf("%s has %d webhooks, want the cluster and profile validators", validatingConfig, len(conf.Webhooks))
	}
	client := stubClient(t, fixtures)

	runScopeHelper(t, client, validatingConfig)

	patches := recordedPatches(t, client)[validatingConfig]
	if len(patches) != 1 {
		t.Fatalf("%d patches applied to %s, want only the profile validator: %v",
			len(patches), validatingConfig, patches)
	}
	patched := applyPatches(t, conf, patches)

	for i, webhook := range patched.Webhooks {
		scoped := hasSelector(webhook.NamespaceSelector)
		clusterScoped := false
		for _, rule := range webhook.Rules {
			if rule.Scope != "Namespaced" {
				clusterScoped = true
			}
		}
		switch {
		case clusterScoped && scoped:
			t.Errorf("webhooks/%d (%s) is cluster scoped but was given a namespaceSelector: "+
				"the validator would then never run", i, webhook.Name)
		case clusterScoped && !scoped:
			// The VcrGpuCluster validator: left exactly as shipped.
			if i != 0 {
				t.Errorf("webhooks/%d (%s) is cluster scoped and unscoped, want only the VcrGpuCluster validator here", i, webhook.Name)
			}
		case !scoped:
			t.Errorf("webhooks/%d (%s) is namespaced but not scoped to labelled namespaces", i, webhook.Name)
		default:
			expressions := selectorExpressions(t, webhook.NamespaceSelector)
			requireSelector(t, expressions, admissionLabelKey, "In", "enabled")
		}
	}
	if hasSelector(patched.Webhooks[0].NamespaceSelector) != hasSelector(conf.Webhooks[0].NamespaceSelector) {
		t.Errorf("the cluster-scoped validator's selector changed")
	}
}

// TestShippedConfigurationsDeclareExplicitScopes guards the assumption the helper
// makes: scoping is derived from `rules[].scope`, so every rule must declare one.
func TestShippedConfigurationsDeclareExplicitScopes(t *testing.T) {
	for key, conf := range shippedConfigurations(t) {
		for i, webhook := range conf.Webhooks {
			if len(webhook.Rules) == 0 {
				t.Errorf("%s webhooks/%d (%s) declares no rules", key, i, webhook.Name)
			}
			for _, rule := range webhook.Rules {
				if rule.Scope != "Namespaced" && rule.Scope != "Cluster" {
					t.Errorf("%s webhooks/%d (%s) has scope %q, want an explicit Namespaced or Cluster: "+
						"the scoping helper reads it", key, i, webhook.Name, rule.Scope)
				}
			}
		}
	}
}

// keysOf returns the map keys, for failure messages.
func keysOf(m map[string]*webhookConf) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
