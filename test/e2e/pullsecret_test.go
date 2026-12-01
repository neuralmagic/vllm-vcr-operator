package e2e

import (
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	vcrv1alpha1 "github.com/neuralmagic/vllm-vcr-operator/api/v1alpha1"
	"github.com/neuralmagic/vllm-vcr-operator/internal/names"
	"github.com/neuralmagic/vllm-vcr-operator/internal/projection"
)

const (
	// privateRegistryHost is the registry the private profile image is served
	// from. Only this host's credentials are configured.
	privateRegistryHost = "registry.example.com"

	// privatePullSecretUser is the username the operator-namespace Secret
	// carries. It is asserted back out of the projected copy.
	privatePullSecretUser = "e2e-profile-puller"

	// workloadOwnPullSecret is a pull Secret the workload itself references, which
	// admission must keep alongside the one it projects.
	workloadOwnPullSecret = "workload-owned-pull"

	// unconfiguredRegistryHost is a host no configured Secret covers: the resolver
	// must fall back to anonymous access for it, so the credential is not applied
	// to every pull.
	unconfiguredRegistryHost = "ghcr.io"
)

// privatePullSecret is the operator-namespace Secret that carries the credentials
// for privateProfileImage.
//
// privatePullSecretValue is deliberately not a real credential: the suite asserts
// it appears in no annotation, event, or status, and only in the copy Kubernetes
// needs for the pull.
func privatePullSecret() *corev1.Secret {
	document, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			privateRegistryHost: map[string]string{
				"username": privatePullSecretUser,
				"password": privatePullSecretValue,
			},
		},
	})
	if err != nil {
		panic(err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: privatePullSecretName, Namespace: operatorNamespace},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: document},
	}
}

// TestPrivateProfileIsPulledWithConfiguredCredentials is the acceptance test the
// profile contract and the specification both require: "pull a private image with
// configured credentials".
//
// It asserts the whole path on a real API server, not the merge helper in
// isolation:
//
//   - reconciliation resolves a profile served from a private registry with the
//     credential the environment's imagePullSecrets carries, and scopes it to that
//     registry's host;
//   - the credential never reaches status, conditions, events, or Pod metadata;
//   - admission admits the unchanged GPU workload pinned to the private profile's
//     digest, and references an operator-managed copy of exactly that credential
//     next to the workload's own imagePullSecrets;
//   - the copy carries the registry entry and is labelled as operator-managed, so
//     the reconciler can rotate and clean it up.
func TestPrivateProfileIsPulledWithConfiguredCredentials(t *testing.T) {
	h := requireSuite(t)
	h.requireReadyEnvironment(t)

	// The operator-namespace Secret the environment will reference. Its cleanup is
	// registered first, so it runs after the environment spec is restored.
	if err := h.client.Create(helperContext(t), privatePullSecret()); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create the operator-namespace pull Secret %s: %v", privatePullSecretName, err)
	}
	t.Cleanup(func() {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: privatePullSecretName, Namespace: operatorNamespace}}
		_ = h.client.Delete(helperContext(t), secret)
	})

	h.setEnvironmentSpec(t, func(spec *vcrv1alpha1.VcrGpuClusterSpec) {
		spec.Profiles = []vcrv1alpha1.ProfileSource{{Image: privateProfileImage}}
		spec.ImagePullSecrets = []vcrv1alpha1.LocalSecretReference{{Name: privatePullSecretName}}
	})

	// 1. Reconciliation reads the private image with the configured credential.
	published := h.waitForProfiles(t, privateProfileImage)
	if published.Digest != privateProfileDigest {
		t.Errorf("status profile digest = %q, want the resolved %q", published.Digest, privateProfileDigest)
	}
	if published.Message != "" {
		t.Fatalf("the private profile was not usable: %s", published.Message)
	}
	assertCredentialFor(t, h, privateRegistryHost, privatePullSecretUser)
	assertCredentialFor(t, h, unconfiguredRegistryHost, "")

	// 2. No diagnostic carries the credential value.
	if status := marshalJSON(t, h.getEnvironment(t).Status); strings.Contains(status, privatePullSecretValue) {
		t.Errorf("status of the VcrGpuCluster carries the pull credential: %s", status)
	}

	// 3. Admission admits the unchanged workload against the private profile.
	h.requireReadyEnvironment(t)
	namespace := h.newNamespace(t)
	pod := podFromTemplate(h.modelserverDeployment(t, namespace))
	pod.GenerateName = ""
	pod.Name = "private-profile-workload"
	pod.Spec.ImagePullSecrets = append(pod.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: workloadOwnPullSecret})

	created := h.createPod(t, pod)

	if got, want := created.Annotations[names.ProfileImageAnnotation], pinnedReference(privateProfileImage, privateProfileDigest); got != want {
		t.Errorf("%s = %q, want the digest-pinned private profile %q", names.ProfileImageAnnotation, got, want)
	}
	if got, want := created.Annotations[names.ProfileAnnotation], profileID; got != want {
		t.Errorf("%s = %q, want the selected profile id %q", names.ProfileAnnotation, got, want)
	}
	provisioner := containerOf(created.Spec.InitContainers, names.ProvisionerContainerName)
	if provisioner == nil {
		t.Fatal("the admitted Pod has no profile provisioner")
	}
	if want := pinnedReference(privateProfileImage, privateProfileDigest); provisioner.Image != want {
		t.Errorf("provisioner image = %q, want the private profile pinned by digest %q", provisioner.Image, want)
	}

	// 4. The workload's own pull secret survives next to the projected copy.
	projectedName := ""
	for _, reference := range created.Spec.ImagePullSecrets {
		switch {
		case reference.Name == workloadOwnPullSecret:
		case strings.HasPrefix(reference.Name, names.PullSecretPrefix):
			if projectedName != "" {
				t.Errorf("imagePullSecrets carry two projected copies: %v", created.Spec.ImagePullSecrets)
			}
			projectedName = reference.Name
		default:
			t.Errorf("imagePullSecrets carries an unexpected entry %q", reference.Name)
		}
	}
	if projectedName == "" {
		t.Fatalf("imagePullSecrets %v carry no operator-projected copy: the private profile would be pulled anonymously",
			created.Spec.ImagePullSecrets)
	}
	// The copy is named after the sources that contributed, so the reconciler can
	// rotate one Secret instead of leaving copies behind.
	if want := projection.Name([]string{privatePullSecretName}); projectedName != want {
		t.Errorf("projected Secret name = %q, want %q for the configured source", projectedName, want)
	}

	projected := &corev1.Secret{}
	key := types.NamespacedName{Namespace: namespace, Name: projectedName}
	if err := h.client.Get(helperContext(t), key, projected); err != nil {
		t.Fatalf("projected Secret %s: %v", key, err)
	}
	if projected.Type != corev1.SecretTypeDockerConfigJson {
		t.Errorf("projected Secret type = %q, want %q", projected.Type, corev1.SecretTypeDockerConfigJson)
	}
	if got := projected.Labels[names.ManagedByLabel]; got != names.OperatorName {
		t.Errorf("projected Secret label %s = %q, want %q", names.ManagedByLabel, got, names.OperatorName)
	}
	if got := projected.Annotations[projection.AppliedToAnnotation]; got != namespace+"/"+created.Name {
		t.Errorf("annotation %s = %q, want %q", projection.AppliedToAnnotation, got, namespace+"/"+created.Name)
	}

	var payload struct {
		Auths map[string]struct {
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(projected.Data[corev1.DockerConfigJsonKey], &payload); err != nil {
		t.Fatalf("projected payload is not a docker config document: %v", err)
	}
	if len(payload.Auths) != 1 {
		t.Errorf("projected payload carries %d registry entries, want only %q: %v",
			len(payload.Auths), privateRegistryHost, payload.Auths)
	}
	entry, ok := payload.Auths[privateRegistryHost]
	if !ok {
		t.Fatalf("projected payload has no %q entry: %v", privateRegistryHost, payload.Auths)
	}
	if entry.Username != privatePullSecretUser || entry.Password != privatePullSecretValue {
		t.Error("the projected entry does not carry the configured credential")
	}

	// 5. The credential value is in that Secret and nowhere else a reader can see.
	if podJSON := marshalJSON(t, created); strings.Contains(podJSON, privatePullSecretValue) {
		t.Errorf("the admitted Pod carries the pull credential value")
	}
	if meta := marshalJSON(t, objectMeta(t, created)); strings.Contains(meta, privatePullSecretValue) {
		t.Errorf("Pod metadata carries the pull credential value: %s", meta)
	}
	for _, message := range eventMessages(t, h, namespace) {
		if strings.Contains(message, privatePullSecretValue) {
			t.Errorf("an event in %s carries the pull credential value: %s", namespace, message)
		}
	}
}

// leaseCredential asserts what the resolver built during reconciliation does with
// a registry host: the configured username for the covered host, and anonymous
// access for every other host. Asserting the callback rather than the code path
// keeps the test on the operator's observable contract with the registry.
func assertCredentialFor(t *testing.T, h *harness, host, wantUsername string) {
	t.Helper()
	options := h.registry.lastOptions()
	if options.Credentials == nil {
		t.Fatalf("reconciliation built no credential callback: a private profile would be pulled anonymously")
	}
	authenticator, err := options.Credentials(helperContext(t), host)
	if err != nil {
		t.Fatalf("resolve the credential for %q: %v", host, err)
	}
	config, err := authenticator.Authorization()
	if err != nil {
		t.Fatalf("authorization for %q: %v", host, err)
	}
	if config.Username != wantUsername {
		t.Errorf("credential username for %q = %q, want %q", host, config.Username, wantUsername)
	}
}

// marshalJSON renders an object for a leak assertion.
func marshalJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode %T: %v", value, err)
	}
	return string(raw)
}
