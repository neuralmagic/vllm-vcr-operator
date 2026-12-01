package version_test

import (
	"testing"

	"github.com/neuralmagic/vllm-vcr-operator/internal/version"
)

// TestStringReportsTheStampedRelease asserts the value the release workflow sets
// is what a binary reports, and that an unstamped build says so instead of
// looking like a tag.
func TestStringReportsTheStampedRelease(t *testing.T) {
	original := version.Version
	t.Cleanup(func() { version.Version = original })

	for _, testCase := range []struct {
		name    string
		stamped string
		want    string
	}{
		{name: "release tag", stamped: "v0.3.0", want: "v0.3.0"},
		{name: "surrounding whitespace", stamped: " v0.3.0\n", want: "v0.3.0"},
		{name: "unstamped default", stamped: "dev", want: "dev"},
		{name: "empty stamp", stamped: "", want: "dev"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			version.Version = testCase.stamped
			if got := version.String(); got != testCase.want {
				t.Errorf("String() = %q, want %q", got, testCase.want)
			}
		})
	}
}
