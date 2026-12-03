package translator_test

import (
	"testing"

	"github.com/neuralmagic/vllm-vcr-operator/internal/plan"
)

// batchGatewayArgs is the modelserver invocation batch-gateway's own manifests
// carry (benchmarks/manifests/vllm/patch-vllm.yaml), with the model swapped for
// one the catalog records: everything else in the workload stays as it is written
// there, including the access-log flag.
//
// It is the shape an integration actually submits — a vLLM deployment sized for a
// GPU, with an observability flag nobody thinks about — so it is worth asserting
// as a whole rather than one setting at a time.
func batchGatewayArgs() []string {
	return []string{
		"--max-model-len=4096",
		"--enable-chunked-prefill",
		"--tensor-parallel-size=1",
		"--disable-access-log-for-endpoints=/health,/metrics,/v1/models",
	}
}

// TestAccessLogEndpointFilterIsAcceptedAndDropped asserts the disposition that
// makes a real workload admissible: --disable-access-log-for-endpoints selects
// which request paths the frontend keeps out of its access log, so nothing a
// simulated server reproduces depends on it.
//
// Accepting it silently would be the approximation this repository refuses; the
// point is that dropping it is exact, and the row says so.
func TestAccessLogEndpointFilterIsAcceptedAndDropped(t *testing.T) {
	admission, err := runTranslate(t, translateCase{
		name: "batch-gateway modelserver",
		args: batchGatewayArgs(),
	}, testEnvironment())
	admitted := mustAccept(t, admission, err)

	// The value never reaches the frontend: it is not a fidelity-preserving
	// forward, it is a documented drop.
	rejectArgs(t, "frontend", admitted.Frontend.Args, "--disable-access-log-for-endpoints")
	rejectArgs(t, "simulator", admitted.Backend.Args, "--disable-access-log-for-endpoints")

	// What the workload asked for that does matter is still recovered. Tensor
	// parallelism and chunked prefill are not forwarded as flags: they are
	// requirements the selected recording must meet, which is why the profile below
	// is asserted rather than the argv.
	requireArgs(t, "frontend", admitted.Frontend.Args, "--max-model-len", "4096")
	if got := admitted.Frontend.Args; !hasArgs(got, testModel) {
		t.Errorf("frontend args %v do not name the served model %q", got, testModel)
	}
	if got := admitted.Profile.ID; got != "qwen3-0.6b-h200-tp1-bf16" {
		t.Errorf("selected profile = %q, want the recording whose topology the workload asked for", got)
	}
}

// TestAccessLogEndpointFilterDoesNotNeedAProfileValue asserts the filter is not a
// profile requirement: a recording captured from a server that kept only some
// paths in its log serves both spellings, because the log is not part of the
// recording. A future row that turned this into a require-profile rule would fail
// here.
func TestAccessLogEndpointFilterDoesNotNeedAProfileValue(t *testing.T) {
	for _, paths := range []string{
		"--disable-access-log-for-endpoints=/health",
		"--disable-access-log-for-endpoints=/health,/metrics,/v1/models",
	} {
		admission, err := runTranslate(t, translateCase{
			name: paths,
			args: []string{paths},
		}, testEnvironment())
		mustAccept(t, admission, err)
	}
}

// TestPlanKeepsTheModelInvocationIntact is a guard on the workload under test
// itself: if the batch-gateway manifest stopped being admissible for an unrelated
// reason, the test above would still pass on the drop while the workload broke.
func TestPlanKeepsTheModelInvocationIntact(t *testing.T) {
	admission, err := runTranslate(t, translateCase{
		name: "batch-gateway modelserver",
		args: batchGatewayArgs(),
	}, testEnvironment())
	admitted := mustAccept(t, admission, err)

	if admitted.Profile.ID == "" {
		t.Fatal("the admitted plan pins no profile")
	}
	assertServingLayout(t, admitted)
}

// assertServingLayout checks the pieces every admitted plan must carry, so a
// change that silently stopped injecting a container is caught here rather than in
// a cluster suite.
func assertServingLayout(t *testing.T, admitted *plan.Admission) {
	t.Helper()
	if admitted.Frontend.Image == "" || admitted.Backend.Image == "" {
		t.Fatalf("admitted plan images: frontend %q backend %q", admitted.Frontend.Image, admitted.Backend.Image)
	}
	if admitted.Profile.Digest == "" {
		t.Fatal("the admitted plan pins no profile digest")
	}
}
