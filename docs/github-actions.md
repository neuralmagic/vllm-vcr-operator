# GitHub Actions

Two composite actions install the operator and pin a profile, for repositories that want
the simulated model server without knowing how it is installed.

| Action | Use when |
| --- | --- |
| [`neuralmagic/vllm-vcr-operator/.github/actions/kind-cluster@v0.3.2`](../.github/actions/kind-cluster/action.yml) | the job has no cluster: it creates a kind cluster first |
| [`neuralmagic/vllm-vcr-operator/.github/actions/install-operator@v0.3.2`](../.github/actions/install-operator/action.yml) | a cluster already exists (kind, cluster-bot, a shared lab cluster) and the job has a kubeconfig |

Both fail unless the result is usable: manager ready, `caBundle` on every admission
entry, nodes advertising `nvidia.com/gpu`, every registered profile resolved to a
digest, and — when a namespace is given — the `VcrGpuProfile` Ready.

## Quick start

```yaml
# A cluster that already exists (the kubeconfig is already configured in the job).
- uses: neuralmagic/vllm-vcr-operator/.github/actions/install-operator@v0.3.2
  with:
    profiles: ghcr.io/neuralmagic/vllm-vcr-profiles:qwen3-0.6b-h200-tp1-bf16-0.1.0
    namespace: ai-e2e
    profile: qwen3-0.6b-h200-tp1-bf16      # optional when the catalog has one entry
```

```yaml
# No cluster needed: kind comes with it.
- id: vcr
  uses: neuralmagic/vllm-vcr-operator/.github/actions/kind-cluster@v0.3.2
  with:
    nodes: "1"                              # default
    profiles: ghcr.io/neuralmagic/vllm-vcr-profiles:qwen3-0.6b-h200-tp1-bf16-0.1.0
    namespace: ai-e2e
- run: kubectl -n ai-e2e apply -f my-model-server.yaml
```

Pin a **release tag** (or a full commit SHA — an abbreviated SHA is rejected by `uses:`).
Both actions install published images, so the ref of the action and `image-tag` are
independent: `@v0.3.2` with `image-tag: latest` follows newer releases.

## What the inputs do

| Input | Default | Notes |
| --- | --- | --- |
| `profiles` | — | **required**, comma-separated image references. An empty list is rejected: an environment with no profile advertises devices and rejects every workload |
| `platform` | `kubernetes` | `openshift` also binds the `privileged` SCC to the device-plugin ServiceAccount, which the plugin needs to reach kubelet's socket |
| `image-tag` | `latest` | the release the four images come from; pin it for reproducible runs |
| `operator-image`, `device-plugin-image`, `frontend-image`, `backend-image` | — | per-image overrides; the simulator defaults to the pinned `vllm-vcr` release |
| `namespace` | — | created, then pinned to `profile`; omit to install without a selection |
| `profile` | — | catalog id; required only when the catalog offers more than one |
| `simulation-node-selector` | `kubernetes.io/os=linux` | which nodes advertise synthetic devices |
| `devices-per-node`, `gpu-type` | `8`, `H200` | scheduling quantity and the recorded accelerator type |
| `cert-manager` | `auto` | `always` requires it, `never` self-signs (what kind needs) |
| `kubeconfig-context` | current | install-operator only |
| `verify-only` | `false` | check an existing installation, change nothing |

Outputs: `operator-namespace`, `namespace`, `profile-id`, `profile-digest`, plus
`kubeconfig` and `cluster-name` from the kind action.

## Things worth knowing

- **Profiles are a list of image references.** Per-profile pull secrets
  (`spec.profiles[].pullSecretName`) are not wired into the action yet; a private
  profile registry needs them, so the action currently only serves public profiles
  (or a cluster whose nodes can pull them anonymously).
- **The profile must match the workload.** Admission rejects a Pod whose model,
  revision, tensor-parallel size, block size, or token budget the recording does not
  cover. The published `qwen3-0.6b-h200-tp1-bf16` profile covers `Qwen/Qwen3-0.6B`
  at TP1, block size 64, prefix caching on, and a per-step budget of 8192 tokens.
- **A kind cluster is a runner-local cluster.** It is discarded when the job ends; there
  is nothing to clean up and nothing to reuse between jobs.
- **OpenShift needs `kubectl` only.** The SCC binding is created as the equivalent
  `ClusterRoleBinding`, so the runner does not need the `oc` CLI.
- Both actions are exercised by
  [`actions-selftest.yaml`](../.github/workflows/actions-selftest.yaml) on every change
  to their paths, against real kind clusters.
