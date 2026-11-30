# 001: Workspaces, Dev Instances and a Shared Model Volume

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. Dev instances, workspaces and the shared model volume work as described here. The per-workflow production endpoints in the original draft were superseded by [002](002-dispatcher-architecture.md) and [004](004-next-gen-dispatcher.md), and the idle-GPU watchdog was never built.

## Context

The platform runs ComfyUI on a Kubernetes GPU cluster for two audiences:

- **People building workflows**, who want the full ComfyUI web UI on a GPU, with their custom nodes and outputs still there tomorrow.
- **Programs calling finished workflows**, which want a headless API.

The first draft served both with per-user instances and one Deployment per production workflow. This record keeps the half that survived, which is the dev-instance model. Production serving is covered in 002 and 004.

## Decision

1. **The container is stateless and the workspace is the persistence.** A *workspace* is a named ReadWriteMany PVC (`workspace-<name>`) mounted at `/workspace`. It holds the user's custom nodes, outputs and any private models. Stopping an instance scales its Deployment to zero and keeps the volume, so a workspace can be resumed later on any node.
2. **One shared model volume for everyone.** Base checkpoints, LoRAs, VAEs and text encoders live on one RWX volume (`comfyui-models`), mounted at `/models` by dev instances, pool pods and training jobs. Adding a model is a download into that volume, never an image rebuild. The model downloader (an Argo WorkflowTemplate) writes there.
3. **One image, two modes.** A single ComfyUI image is used everywhere, with no weights baked in. `COMFYUI_MODE=dev` runs the full UI and `COMFYUI_MODE=api` runs headless for the pools.
4. **The platform service manages the lifecycle.** A small Go service with a Vite UI and an MCP endpoint creates, lists, starts, stops and deletes workspaces and instances through the Kubernetes API. Instances render from templates in `gitops/platform/templates/` (mirrored into a ConfigMap) and carry `comfyui.jamandtea.net/workspace` and `comfyui.jamandtea.net/type` labels, which the service uses to find them.
5. **Instances are private.** Each instance gets its own private hostname. On the reference cluster (tcluster) this is a Tailscale LoadBalancer Service, and the platform service reads the hostname back from the Service to show the user a link. Any internal LoadBalancer, Ingress or `kubectl port-forward` works the same way.

## Consequences

- Pods can be rescheduled freely, including onto preemptible nodes: a restarted instance reattaches its workspace and loses only in-flight generations.
- Everything depends on a ReadWriteMany storage class (EFS on the reference cluster; NFS, Filestore or CephFS elsewhere). See `docs/deploying.md`.
- The platform service has no authentication of its own. It creates GPU Deployments and writes to `/models`, so it must sit on a private network or behind an authenticating proxy.
- Dev instances request one full GPU each and are scheduled at a lower priority than production pools (the `standard` queue and priority class when KAI Scheduler is present). An idle instance holds its GPU until someone stops it. The watchdog that would scale idle instances to zero was designed and not built.
- Per-workflow production Deployments (six Kubernetes objects per workflow) were dropped in favour of shared pools. See [002](002-dispatcher-architecture.md).
