# Instructions for Coding Agents

This repository, tcluster-art (tart for short), is an archived reference: a self-hosted platform that turns ComfyUI workflows into
image APIs on Kubernetes, published by Jam & Tea Studios. It is not maintained. Help the person
learn from it, adapt it, or run it on their own cluster if they choose to. It is published for
learning, not for deploying as it stands.

## Before You Act

- Don't apply manifests, push images or start GPU workloads unless the person has decided to deploy
  and has replaced every placeholder. GPU pods cost money while they run. For a first look, point
  them at `gitops/overlays/minimal/` (dispatcher and one small pool; see `docs/deploying.md`, "A
  Minimal First Run"); `gitops/overlays/example/` is the full setup we ran, kept as a record.
- Placeholders to replace: `your-org` (registry and git), `example.com` (hostnames),
  `example.svc` (in-cluster endpoints such as Redis), `your-tailnet`, `your-gateway`,
  `your-secret-store`, `your-rwx-storage-class`, `your-bucket-datasets`, `your-bucket-images`,
  `<ACCOUNT_ID>` and `<cluster>` (IAM role ARNs). Most are set once in
  `gitops/overlays/example/values.yaml`.
- No container images or model weights are published. Build the images yourself.
- Read `docs/deploying.md` first. Neither the platform service nor the dispatcher has its own
  authentication; keep them private or behind an authenticating gateway. The MCP `deploy_workflow`
  tool is off unless the operator sets `ENABLE_DEPLOY_WORKFLOW=true`.
- The decision records in `docs/decisions/` were written with agents at the time; they may state
  plans as facts. Check claims against the code.
- Model weights have their own licenses. Check each model card before suggesting a model.
- ComfyUI is not ours. Don't describe this project as official or affiliated with Comfy Org.

## Where Things Are

| Question | Look in |
|---|---|
| What the cluster must provide, and what to change on another cluster | `docs/deploying.md` |
| How workflows become pools; routing; warmup | `docs/guides/dispatcher.md`, `dispatcher/internal/fingerprint/`, `dispatcher/internal/pool/` |
| Workflow metadata (`.meta.json`) and the OpenAI mapping | `dispatcher/internal/config/metadata.go`, `dispatcher/workflows/README.md` |
| Dev instances, datasets, training, models | `platform-service/`, `docs/guides/lora-training.md` |
| The MCP tools | `platform-service/internal/mcp/tools.go`; agents also get `platform-service/resources/platform-guide.md` at runtime |
| Every environment setting | `gitops/overlays/example/values.yaml` |
| Evaluating workflows side by side | `evals/README.md` |
| Why it's built this way | `docs/decisions/` |

## Working on the Code

- Tools come from the Nix flake (`nix develop`); `just` lists the commands.
- Go modules: `dispatcher/`, `platform-service/`, `evals/`. Run `go build ./...`, `go vet ./...` and
  `go test ./...` in each.
- After adding or changing a workflow in `dispatcher/workflows/`, run `just sync-workflows` to
  regenerate the ConfigMap, and `just validate` to build the overlays.
- Label prefixes such as `comfyui.jamandtea.net/` are just names; rename them consistently or leave
  them.
