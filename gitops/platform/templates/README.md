# Workspace Templates

These files are rendered by the platform service when it creates a dev
instance or workspace volume. The `comfyui-templates` ConfigMap is generated
from them by `configMapGenerator` in `../kustomization.yaml`; edit them here.

Placeholders, substituted at runtime by the platform service:

| Placeholder | Value |
|---|---|
| `{WORKSPACE}` | The workspace name |
| `{COMFYUI_IMAGE}` | The platform service's `COMFYUI_IMAGE` env var |
| `{STORAGE_CLASS}` | The platform service's `STORAGE_CLASS` env var (must support ReadWriteMany) |

A placeholder without a value makes instance creation fail with an error that
names it.

Cluster-specific settings that are not placeholders, and that you may need to
edit for your cluster (see `docs/deploying.md`):

- `deployment.yaml`: `schedulerName`, `priorityClassName` and the
  `kai.scheduler/queue` label (KAI Scheduler; remove all three for the default
  scheduler), and the `node.jamandtea.net/preemptible` toleration.
- `service.yaml`: a Tailscale-operator LoadBalancer. For another private
  LoadBalancer, change `loadBalancerClass` and the annotations; the platform
  service falls back to the Service's load-balancer ingress address for the
  instance URL.
