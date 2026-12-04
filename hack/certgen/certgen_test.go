// Package certgen tests hack/lib/certs.sh, the webhook certificate path
// hack/install.sh uses when a cluster has no cert-manager.
//
// The certificate is not decoration: the admission registrations are HTTPS-only and
// fail-closed, so a certificate the API server cannot verify stops every Pod
// creation in the admitted namespaces. These tests assert what the API server
// checks — SANs, serverAuth usage, the issuing CA — and that the caBundle helper
// reaches every webhook entry, which is the part that silently breaks when a copy
// is pasted next to it.
package certgen

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
)

const (
	service   = "vllm-vcr-operator-webhook-service"
	namespace = "vllm-vcr-operator-system"

	mutatingConfig   = "mutatingwebhookconfiguration/vllm-vcr-operator-mutating-webhook"
	validatingConfig = "validatingwebhookconfiguration/vllm-vcr-operator-validating-webhook"
)

// helperPath resolves hack/lib/certs.sh from this package.
func helperPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "lib", "certs.sh"))
	if err != nil {
		t.Fatalf("resolve helper path: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("helper is missing: %v", err)
	}
	return path
}

// runBash sources the helper and runs one command in it.
func runBash(t *testing.T, script string) (string, error) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not available")
	}
	command := fmt.Sprintf("set -euo pipefail; source %q; %s", helperPath(t), script)
	out, err := exec.Command(bash, "-c", command).CombinedOutput()
	return string(out), err
}

// generateCert runs the generator and returns the parsed serving certificate, the
// CA that signed it, and the key pair.
func generateCert(t *testing.T) (leaf, ca *x509.Certificate, pair tls.Certificate) {
	t.Helper()
	if out, err := runBash(t, `command -v "${OPENSSL:-openssl}" >/dev/null && echo found`); err != nil || !strings.Contains(out, "found") {
		t.Skipf("openssl is not reachable from this shell, so the certificate path cannot be exercised here: %v\n%s", err, out)
	}
	dir := t.TempDir()
	if out, err := runBash(t, fmt.Sprintf("generate_self_signed_cert %q %q %q", dir, service, namespace)); err != nil {
		t.Fatalf("generate_self_signed_cert: %v\n%s", err, out)
	}

	// LoadX509KeyPair is itself the assertion that tls.key belongs to tls.crt.
	var err error
	if pair, err = tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")); err != nil {
		t.Fatalf("serving certificate and key do not belong together: %v", err)
	}
	leaf, err = x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatalf("parse tls.crt: %v", err)
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		t.Fatalf("read ca.crt: %v", err)
	}
	block, _ := pem.Decode(caPEM)
	if block == nil {
		t.Fatalf("ca.crt is not PEM: %q", caPEM)
	}
	if ca, err = x509.ParseCertificate(block.Bytes); err != nil {
		t.Fatalf("parse ca.crt: %v", err)
	}
	return leaf, ca, pair
}

// TestServingCertificateNamesTheWebhookService asserts the SANs the API server
// verifies when it dials the admission Service.
func TestServingCertificateNamesTheWebhookService(t *testing.T) {
	leaf, _, _ := generateCert(t)

	want := []string{
		service,
		service + "." + namespace,
		service + "." + namespace + ".svc",
		service + "." + namespace + ".svc.cluster.local",
	}
	have := map[string]bool{}
	for _, name := range leaf.DNSNames {
		have[name] = true
	}
	for _, name := range want {
		if !have[name] {
			t.Errorf("serving certificate is missing SAN %q (has %v)", name, leaf.DNSNames)
		}
	}
	if len(leaf.IPAddresses) != 1 || leaf.IPAddresses[0].String() != "127.0.0.1" {
		t.Errorf("IP SANs = %v, want 127.0.0.1 so a port-forward can be probed", leaf.IPAddresses)
	}
}

// TestServingCertificateIsAUsableServerCertificate asserts key usage, that the CA
// signed it, and that it lives long enough not to strand an install.
func TestServingCertificateIsAUsableServerCertificate(t *testing.T) {
	leaf, ca, _ := generateCert(t)

	serverAuth := false
	for _, usage := range leaf.ExtKeyUsage {
		if usage == x509.ExtKeyUsageServerAuth {
			serverAuth = true
		}
	}
	if !serverAuth {
		t.Errorf("extended key usage %v does not include serverAuth: the API server would reject the certificate", leaf.ExtKeyUsage)
	}
	if err := leaf.CheckSignatureFrom(ca); err != nil {
		t.Errorf("serving certificate is not signed by the generated CA: %v", err)
	}
	if !ca.IsCA || ca.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Errorf("ca.crt is not a signing CA (IsCA=%v, KeyUsage=%v)", ca.IsCA, ca.KeyUsage)
	}
	if years := leaf.NotAfter.Sub(leaf.NotBefore).Hours() / 24 / 365; years < 1 {
		t.Errorf("serving certificate is valid for %.1f years; an install that outlives it wedges admission", years)
	}
}

// TestCertificateGenerationIsRepeatable asserts two runs produce independent
// material, so a re-install never reuses a key by accident.
func TestCertificateGenerationIsRepeatable(t *testing.T) {
	firstLeaf, _, firstPair := generateCert(t)
	secondLeaf, _, secondPair := generateCert(t)

	if firstLeaf.SerialNumber.Cmp(secondLeaf.SerialNumber) == 0 {
		t.Error("two generations produced the same serial number")
	}
	firstKey, err := x509.MarshalPKIXPublicKey(firstPair.PrivateKey.(interface{ Public() any }).Public())
	if err != nil {
		t.Fatalf("marshal first public key: %v", err)
	}
	secondKey, err := x509.MarshalPKIXPublicKey(secondPair.PrivateKey.(interface{ Public() any }).Public())
	if err != nil {
		t.Fatalf("marshal second public key: %v", err)
	}
	if string(firstKey) == string(secondKey) {
		t.Error("two generations produced the same key")
	}
}

// TestPublishCABundleReachesEveryEntry drives the caBundle helper and applies what
// it produced. The validating configuration serves two webhooks, and an entry left
// with an empty caBundle makes the API server reject the objects it guards.
func TestPublishCABundleReachesEveryEntry(t *testing.T) {
	fixtures := map[string][]string{
		mutatingConfig:   {"pod-mutator.vcr.opendatahub-io"},
		validatingConfig: {"vcrgpucluster-validator.vcr.opendatahub-io", "vcrgpuprofile-validator.vcr.opendatahub-io"},
	}
	stub, dir := stubClient(t, fixtures)
	if out, err := runBash(t, fmt.Sprintf("KUBE_CMD=%q publish_ca_bundle %q %s %s",
		stub, "ZmFrZS1jYQ==", mutatingConfig, validatingConfig)); err != nil {
		t.Fatalf("publish_ca_bundle: %v\n%s", err, out)
	}

	patches := recordedPatches(t, filepath.Join(dir, "patches.log"))
	for cfg, names := range fixtures {
		got, ok := patches[cfg]
		if !ok {
			t.Errorf("%s: no caBundle patch was applied", cfg)
			continue
		}
		applied := applyPatches(t, []byte(fixtureDocument(names)), got)
		var doc struct {
			Webhooks []struct {
				Name         string `json:"name"`
				ClientConfig struct {
					CABundle string `json:"caBundle"`
				} `json:"clientConfig"`
			} `json:"webhooks"`
		}
		if err := json.Unmarshal(applied, &doc); err != nil {
			t.Fatalf("%s: decode patched configuration: %v", cfg, err)
		}
		if len(doc.Webhooks) != len(names) {
			t.Fatalf("%s: %d webhooks after patching, want %d", cfg, len(doc.Webhooks), len(names))
		}
		for i, webhook := range doc.Webhooks {
			if webhook.ClientConfig.CABundle != "ZmFrZS1jYQ==" {
				t.Errorf("%s webhooks/%d (%s): caBundle = %q, want the published value", cfg, i, webhook.Name, webhook.ClientConfig.CABundle)
			}
		}
	}
}

// TestPublishCABundleReplacesAnExistingEntry asserts `add` overwrites a caBundle
// the renderer already set, which is what makes the helper safe on re-install.
func TestPublishCABundleReplacesAnExistingEntry(t *testing.T) {
	fixture := `{"webhooks":[{"name":"pod-mutator.vcr.opendatahub-io","clientConfig":{"caBundle":"c3RhbGU=","service":{"name":"svc"}}}]}`
	stub, dir := stubClient(t, map[string][]string{mutatingConfig: {"pod-mutator.vcr.opendatahub-io"}})
	if err := os.WriteFile(filepath.Join(dir, fixtureFile(mutatingConfig)), []byte(fixture), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	if out, err := runBash(t, fmt.Sprintf("KUBE_CMD=%q publish_ca_bundle %q %s", stub, "bmV3", mutatingConfig)); err != nil {
		t.Fatalf("publish_ca_bundle: %v\n%s", err, out)
	}
	applied := applyPatches(t, []byte(fixture), recordedPatches(t, filepath.Join(dir, "patches.log"))[mutatingConfig])
	if !strings.Contains(string(applied), `"caBundle":"bmV3"`) {
		t.Errorf("caBundle was not replaced: %s", applied)
	}
}

// TestPublishCABundleRefusesAnEmptyCA asserts a silent empty caBundle is an error
// rather than a registration the API server will reject later.
func TestPublishCABundleRefusesAnEmptyCA(t *testing.T) {
	stub, _ := stubClient(t, map[string][]string{mutatingConfig: {"pod-mutator.vcr.opendatahub-io"}})
	out, err := runBash(t, fmt.Sprintf("KUBE_CMD=%q publish_ca_bundle %q %s", stub, "", mutatingConfig))
	if err == nil {
		t.Fatalf("publish_ca_bundle accepted an empty caBundle: %s", out)
	}
	if !strings.Contains(out, "empty caBundle") {
		t.Errorf("error does not name the problem: %s", out)
	}
}

// TestCertManagerDetectionUsesTheCRD asserts detection is by CRD, not by a
// Deployment name cert-manager is free to change.
func TestCertManagerDetectionUsesTheCRD(t *testing.T) {
	absent, _ := stubClient(t, nil)
	if out, _ := runBash(t, fmt.Sprintf("cert_manager_present %q || echo absent", absent)); !strings.Contains(out, "absent") {
		t.Errorf("a client without the CRD was reported present: %s", out)
	}

	present, _ := stubClient(t, map[string][]string{"crd/certificates.cert-manager.io": nil})
	if out, err := runBash(t, fmt.Sprintf("cert_manager_present %q && echo present", present)); err != nil || !strings.Contains(out, "present") {
		t.Errorf("a client serving the CRD was reported absent: %v\n%s", err, out)
	}
}

// fixtureDocument renders a webhook configuration with the given entry names.
//
// Each entry carries a clientConfig, as a real registration must: the caBundle is
// added inside it, and JSON patch cannot create that parent object.
func fixtureDocument(names []string) string {
	type entry struct {
		Name         string         `json:"name"`
		ClientConfig map[string]any `json:"clientConfig"`
	}
	doc := struct {
		Webhooks []entry `json:"webhooks"`
	}{}
	for _, name := range names {
		doc.Webhooks = append(doc.Webhooks, entry{
			Name:         name,
			ClientConfig: map[string]any{"service": map[string]any{"name": "vllm-vcr-operator-webhook-service"}},
		})
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// fixtureFile is the stub's file name for a configuration key.
func fixtureFile(key string) string {
	return strings.NewReplacer("/", "-", ".", "_").Replace(key) + ".json"
}

// stubClient writes a client command that answers `get CONFIG` with the fixture's
// webhook names, `get crd/...` from a marker file, and records patches.
func stubClient(t *testing.T, fixtures map[string][]string) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	for key, names := range fixtures {
		path := filepath.Join(dir, fixtureFile(key))
		if key == "crd/certificates.cert-manager.io" {
			if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
				t.Fatalf("write crd marker: %v", err)
			}
			continue
		}
		if err := os.WriteFile(path, []byte(fixtureDocument(names)), 0o600); err != nil {
			t.Fatalf("write fixture %s: %v", key, err)
		}
	}

	script := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
fixture_dir=%q
log=%q
command="$1"; shift
file="$fixture_dir/$(printf '%%s' "$1" | tr '/.' '-_').json"
case "$command" in
  get)
    if [[ "$1" == "crd" ]]; then
      crd="$fixture_dir/$(printf '%%s' "crd-$2" | tr '/.' '-_').json"
      [[ -f "$crd" ]] || { echo "stub: crd $2 is not served" >&2; exit 1; }
      echo '{}'
      exit 0
    fi
    [[ -f "$file" ]] || { echo "stub: no fixture for $1" >&2; exit 1; }
    printf '%%s' "$(cat "$file.names")"
    ;;
  patch)
    cfg="$1"; shift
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
    echo "stub: unexpected command $command" >&2
    exit 2
    ;;
esac
`, dir, filepath.Join(dir, "patches.log"))
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatalf("write stub client: %v", err)
	}
	// The webhook-name sidecars are what `get ... jsonpath=names` answers.
	for key, names := range fixtures {
		if key == "crd/certificates.cert-manager.io" {
			continue
		}
		path := filepath.Join(dir, fixtureFile(key)+".names")
		if err := os.WriteFile(path, []byte(strings.Join(names, " ")), 0o600); err != nil {
			t.Fatalf("write names for %s: %v", key, err)
		}
	}
	return filepath.Join(dir, "kubectl"), dir
}

// recordedPatches reads the stub's log into CONFIG -> patches.
func recordedPatches(t *testing.T, path string) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(path)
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
			t.Fatalf("malformed log line %q", line)
		}
		patches[parts[0]] = append(patches[parts[0]], parts[1])
	}
	return patches
}

// applyPatches applies JSON patches with the library the API server uses.
func applyPatches(t *testing.T, doc []byte, patches []string) []byte {
	t.Helper()
	for _, patch := range patches {
		decoded, err := jsonpatch.DecodePatch([]byte(patch))
		if err != nil {
			t.Fatalf("decode patch %s: %v", patch, err)
		}
		doc, err = decoded.Apply(doc)
		if err != nil {
			t.Fatalf("patch does not apply: %v\npatch: %s", err, patch)
		}
	}
	return doc
}
