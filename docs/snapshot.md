# Snapshot and Deployment Review

This is a reference snapshot of how the platform was run in June 2026. It preserves the source
versions rather than attempting a full upgrade for release. The examples, configuration cleanup
and portability fixes were prepared later; they do not establish that the complete system runs
on a current cluster.

Before deploying a fork, review and update **every service and build dependency**, then validate
the resulting combination on your own cluster. Keeping the source snapshot makes the history
easier to understand and avoids presenting an untested upgrade as the original system. It also
leaves compatibility, vulnerability review and upgrade work to the adopter.

## What Is Fixed and What Still Floats

The original deployment kept no record of custom-node commits, image digests or resolved Python
packages. For this release, those inputs are pinned to what upstream published on or before
2026-06-18, the date of the original repository's last commit. These are the nearest match to the
snapshot, chosen from public release history. They are not a recovered record of what ran.
Each pin carries a dated `# pinned` comment saying how it was chosen.

| Area | State in this snapshot |
|---|---|
| Go applications | Each module has `go.mod` and `go.sum`. All three modules (`dispatcher/`, `platform-service/` and `evals/`) declare `go 1.26.0`, which the Nix environment provides. |
| UI | `package-lock.json` fixes the npm dependency tree used by `npm ci`. |
| Development environment | `flake.lock` fixes the Nix inputs. This does not lock inputs fetched by container builds. |
| ComfyUI | Tag `v0.20.1`, and the build checks that the tag is commit `64b8457f`. The repository has moved to `Comfy-Org/ComfyUI`; GitHub redirects the old URL. |
| Custom nodes | `containers/comfyui/custom-nodes.txt` gives each node a commit: the last commit on its default branch on or before 2026-06-18. The build fetches that exact commit. ComfyUI and four of the nodes are GPL-3.0; the file notes each licence as GitHub reports it. |
| Python, ComfyUI image | PyTorch and xFormers (`0.0.35`) have exact versions. ComfyUI and custom-node requirements are still resolved at build time against `constraints.txt`, but uv only considers packages published by the end of 2026-06-18 (`--exclude-newer`). That reproduces the versions available then; it is a date bound, not a lockfile. |
| Python, trainer and downloader | Trainer requirements and its PyTorch stack have exact versions. The downloader installs a hash-checked `requirements.txt` resolved with the same date bound. |
| Base and helper images | Third-party images in `containers/`, `gitops/` and `examples/ci-argo/` are referenced as `tag@sha256:digest`. Where a tag had last been pushed before the snapshot, the digest is the one the snapshot would have pulled. Where it has been rebuilt since, as with `python:3.12.13-slim-trixie`, the digest is today's build of that tag. |
| Model downloads | The ComfyUI build pre-caches BiRefNet files, including Python code and weights, from `1038lab/BiRefNet` at revision `dfda7c00`. That Hugging Face repository states no licence; check BiRefNet's upstream terms. |
| First-party images | No images were published. The `ghcr.io/your-org/*:latest` entries are placeholders: build the images yourself and replace them with your own tags or digests in `values.yaml` and the `images:` block. |

Some things still float:

- **OS packages.** `apt-get` installs whatever the distribution mirrors carry on the day you
  build.
- **Distroless base.** `dispatcher/` and `platform-service/` pin `golang:1.26.4` and
  `node:22.23.0` by digest, but `gcr.io/distroless/static-debian12` has no versioned tags, so its
  digest is the one current when we pinned it (2026-11-29), not the snapshot's.
- **Build-time scripts.** Custom-node `install.py` scripts run during the build and may fetch
  more.
- **Runtime downloads.** ComfyUI-Manager and the custom nodes can fetch code and weights while
  running. Weights outside the image are not pinned: the model-download job takes whatever
  revision you give it, `main` by default.

One helper image had to be replaced. `bitnami/kubectl:1.34` no longer exists on Docker Hub, so
the workflow-deploy template uses `alpine/k8s:1.34.9`, the kubectl 1.34 patch current at the
snapshot. It is a substitute, not what ran.

Pins are not reviews. Before you build, check each pinned commit, model revision and image
against current advisories and its licence. Bump the ones you need to.

## Deployment Review

Start with [the deployment contract](deploying.md). Check Kubernetes APIs and controllers, GPU
drivers/CUDA/PyTorch compatibility, storage and cloud credentials, dependency advisories, image
provenance, and model/custom-node terms. Build and inspect the images before scheduling GPU
work. Run the example workflows and measure their VRAM use; the supplied figures are estimates.

The platform service and dispatcher have no built-in authentication. Tailnet access grants
access to their APIs; it does not add application roles. Configure your own Tailscale operator,
tags, hostnames and access policy, or an authenticating gateway. The Redis client used by the
dispatcher has neither password nor TLS settings; keep that endpoint private and restrict
clients. These are properties of this snapshot, not requirements to expose services that way.

## Validation Limits

Local release checks cover Go builds, vet and tests, the UI build, the evals pipeline with fake
providers, workflow loading and pool planning, generated configuration, and Kustomize rendering.
Secret and identifier scans help check the release contents. These checks do not establish
container build success, a secure deployment, live provider compatibility, GPU execution,
training correctness or measured VRAM requirements. No cluster or GPU workload was run during
release preparation.
