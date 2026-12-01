# vllm-vcr-operator — working agreement

Read before touching code.

## Sources of truth (in priority order)

1. `vllm-vcr-operator-spec.md` — the specification. Never edit it.
2. `docs/contracts/*.md` — binding contracts:
   - `profile-image.md` (profile OCI image + metadata schema)
   - `admission.md` (webhook behavior + provenance annotations)
   - `runtime-layout.md` (process/container layout)
3. `api/v1alpha1/` — the `VcrGpuCluster` (cluster) and `VcrGpuProfile` (namespaced)
   APIs. Treat as frozen unless the
   ticket says otherwise; changes need an API review.
4. `internal/names/names.go` — shared identifiers. Do not duplicate literals.

Prior art for `vllm-vcr play`, trace formats, and llm-d fixture deployments lives
in a checkout of [vllm-vcr](https://github.com/neuralmagic/vllm-vcr) — set
`VLLM_VCR_DIR` to it: `docs/control-api.md`, `docs/trace-replay/`,
`deploy/llm-d-prefix-cache/`, `deploy/trace-capture/base/offline-replay.yaml`, and
`src/lib.rs` (`Opt`, the `play` flags).

## Conventions

- Go 1.26, module `github.com/neuralmagic/vllm-vcr-operator`.
- Tests are written first: red, green, refactor, at an exported seam.
  Test behavior through exported interfaces; no assertions on private fields.
- Packages stay pure where possible. Kubernetes client access is confined to
  `internal/controller` and `internal/webhook`; `internal/profile`,
  `internal/vllm`, `internal/translator`, and `internal/runtime` must be
  unit-testable without a cluster.
- No secret values in logs, errors, annotations, events, or status.
- Rejection over silent approximation: unsupported configuration must produce an
  error that names the setting and the reason.
- Do not edit `cmd/manager/main.go` — the integrator wires packages there.

## Commands

```bash
go build ./...                  # compile
go test ./...                   # unit tests
make test-e2e                   # envtest acceptance suite (needs assets)
make manifests generate         # regenerate CRD/deepcopy after API edits
~/go/bin/controller-gen object:headerFile="" paths="./..."
```

`controller-gen` and `setup-envtest` are installed in `~/go/bin`.

## Layout

| Path | Owner topic |
| --- | --- |
| `api/v1alpha1` | VcrGpuCluster + VcrGpuProfile APIs |
| `internal/vllm` | vLLM invocation/config resolution |
| `internal/profile` | profile metadata, catalog, selection |
| `internal/translator` | settings policy → admission plan |
| `internal/runtime` | plan → Pod mutation/container specs |
| `internal/webhook` | admission + validation webhooks, secret projection |
| `internal/controller` | environment, device-plugin, profile reconcilers |
| `internal/deviceplugin` | kubelet device-plugin gRPC server |
| `internal/supervisor` | frontend/simulator lifecycle supervision |
| `internal/registry` | OCI profile metadata/digest resolution |
| `internal/credentials` | docker config format, registry-host identity, authenticators |
| `internal/pullsecrets` | which pull Secrets apply to a profile image |
| `internal/projection` | projected pull-secret copies, shared by admission and the reconciler |
| `internal/rejection` | the one structured rejection admission reports |
| `internal/version` | the release tag stamped at build time, reported by the binaries |
| `pkg/profile` | the public profile-contract surface for profile producers |
| `cmd/*` | binaries (manager, deviceplugin, supervisor, profileexport) |
| `config/` | kustomize manifests, CRD, RBAC, webhook config |
| `hack/` | install/verification scripts; `hack/upstreamcheck` and `hack/admissionscope` test them |
| `test/e2e` | envtest acceptance tests |
| `test/cluster` | kind-based cluster acceptance (scheduling, allocation, lifecycle) |
| `test/spike` | runtime/serving spike harnesses (skipped without images) |
| `test/fixtures` | the unchanged llm-d workloads and environments the suites submit |
| `test/images` | stub frontend/backend images for the cluster suite |
