// Package version reports the release a binary was built from.
//
// The value is settable at link time, which is what the release workflow does:
//
//	go build -ldflags "-X github.com/neuralmagic/vllm-vcr-operator/internal/version.Version=v0.3.0"
//
// A build from a checkout, or one whose stamping was forgotten, reports "dev" so
// that an unstamped binary is recognisable rather than looking like a real tag.
package version

import "strings"

// Version is the release tag stamped at build time. It is a variable rather than
// a constant because the linker can only set variables.
var Version = "dev"

// String returns the stamped version, or "dev" when the build carries none.
func String() string {
	trimmed := strings.TrimSpace(Version)
	if trimmed == "" {
		return "dev"
	}
	return trimmed
}
