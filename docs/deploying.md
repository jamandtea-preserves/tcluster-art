# Deploying

This platform is an application that runs on a Kubernetes cluster you already
operate. It was built and run on **tcluster**, an EKS-based AI/ML cluster
distribution released separately, and every manifest here assumes what
tcluster provides. This page lists those assumptions as interfaces, says
which ones the platform cannot do without, and names the setting to change
for each one on another cluster.

This is "how we ran it", not a packaged product. There is no Helm chart and no
installer: the deployment is the kustomize tree in `gitops/`, with every
environment-specific value collected in one overlay,
[`gitops/overlays/example/`](../gitops/overlays/example/).

## Why Build It on a Cluster Like tcluster

tcluster-art is an example of the kind of application a cluster like tcluster is for. tcluster's
[application contract](https://github.com/jamandtea-preserves/tcluster/blob/main/docs/app-contract.md)
lists what an application on it can assume. This platform uses almost every row:

- **GPUs by need, from zero.** GPU node groups scale up when a pod asks and down when it
  leaves. The GPU Operator labels each node with its GPU memory, which is what the dispatcher's
  VRAM placement selects on, and KAI Scheduler lets production pools take scarce GPUs ahead of
  dev instances and training.
- **Storage.** A ReadWriteMany model cache that pool pods, dev instances, training and downloads
  all mount, a dynamically provisioned volume per workspace, and S3 with pod credentials.
- **Batch work.** Argo Workflows was already there, so training, captioning, model downloads
  and in-cluster image builds (BuildKit into ECR) are templates, not a new system.
- **Access.** The Tailscale operator gives every dev instance a private, friendly URL, with no
  login system to build. Envoy Gateway with an API-key policy fronts the public dispatcher.
- **Shared services.** Redis for jobs, MLflow for training runs and evals, Prometheus and
  Grafana, External Secrets, and ArgoCD, so committing a workflow deployed it.

That changed what building the platform meant:

- **The first version shipped in a night.** The platform's first commit was on the evening of
  2026-03-06, and dev instances were being created and torn down by the next day. The work was
  the application: GPUs, storage, private URLs, delivery and secrets were already in place.
- **Each new need was a small change to the cluster.** In tcluster's history for April 2026 the
  platform asks for ArgoCD Applications, IAM roles, buckets, a larger Redis, dashboards, a queue
  quota and GPU node groups. None of those is a new platform; each extends one the cluster
  already ran.
- **GPUs were shared.** The pools ran beside the cluster's other GPU work, under the same queues
  and priorities. When we moved pools to a new GPU generation
  ([rca-2026-04-29](decisions/rca-2026-04-29-gpu-fleet-migration.md)), the new GPUs came as
  tcluster node groups, and the pools followed them through their declared VRAM.
- **A hosted service added little.** Hosted services that run ComfyUI workflows on serverless
  GPUs solve the cluster part for you. Because we already had tcluster, what was left for them
  to add was small next to the control we needed over models, warm pools and latency. Without
  a cluster like it, a hosted service may well be the better choice.

The rest of this page is the other side of the same coin: every one of those conveniences is an
assumption a fork has to meet or replace.

Read [the snapshot policy](snapshot.md) before building. Review and update every service and
build dependency before deployment; this release has not received a full upgrade, and several
container inputs still float.

## Before You Start: Access

**How we ran it.** The platform was built to be internal. The platform
service and the dev instances were only ever reachable inside our tailnet, where the team found
them through tcluster's private
[homepage](https://github.com/jamandtea-preserves/tcluster/blob/main/docs/guides/09-homepage.md)
([Tailscale setup](https://github.com/jamandtea-preserves/tcluster/blob/main/docs/guides/10-tailscale.md)).
The dispatcher was reachable inside the tailnet, or as a backend to another
project, with access restricted at the cluster and cloud layer. That explains
why neither has authentication of its own; it doesn't excuse it. If you run
it, keep it internal, or expose it carefully as a backend behind an
authenticating gateway.

**The platform service has no authentication of its own.** It serves the web
UI, the REST API and the MCP endpoint. Anyone who can reach it can:

- start and stop GPU dev instances, which cost money while they run;
- create and delete workspaces, and write files to the shared models volume
  (uploaded images, promoted LoRAs, model downloads from the allowed hosts);
- start training, captioning and download jobs, and read their logs;
- call the dispatcher through the service's proxy;
- with `enable-deploy-workflow: "true"`, commit a workflow to your GitOps
  repository and push it with the token in `github-credentials`. This is off
  by default; the manual path is in the
  [dispatcher guide](guides/dispatcher.md#3-deploy-the-workflow).

As we ran it, the service also trusted the browsers on that network. Its REST
handlers decode a request body whatever its content type, and the MCP SDK it
pins (go-sdk v0.2.0) checks neither a request's `Origin` nor its content type
([GHSA-89xv-2j6f-qhc8](https://github.com/advisories/GHSA-89xv-2j6f-qhc8)).
So a web page open in the browser of anyone who could reach the service could
POST to the API or call the MCP tools, with no CORS preflight to stop it. For
publication, the service refuses cross-origin browser requests on every route
(`rootHandler` in `platform-service/cmd/server/main.go`), and `/mcp` also
refuses any POST that is not JSON (`guardCrossSite` in
`platform-service/internal/mcp/server.go`). The web UI is same-origin, and
coding agents and scripts send no browser headers, so both still work. The
SDK is still v0.2.0, with three other advisories open; see
[the snapshot](snapshot.md#known-vulnerabilities-in-the-pinned-dependencies).

Dev instances run the full ComfyUI UI, with ComfyUI-Manager installed, so
anyone who can reach an instance can install custom nodes and run arbitrary
code in that pod.

The platform service's account can create Deployments, Services and
PersistentVolumeClaims in the `comfyui` namespace, so anything that takes
over the service can start a pod that mounts any Secret in that namespace.
Keep the namespace for this platform alone, use tokens with the narrowest
scope you can (a fine-grained GitHub token for one repository, read-only
Hugging Face and CivitAI tokens), and consider an admission policy that
limits what the service account may create.

Run the platform service only on a private network (tcluster uses a
Tailscale-operator LoadBalancer; restrict it with your tailnet policy, see
below) or behind an authenticating proxy. For a first look, `kubectl -n
comfyui port-forward svc/comfyui-platform 8090:80` is enough.

**The dispatcher has no authentication of its own either.** The example
overlay publishes it through a Gateway API `HTTPRoute` with an Envoy Gateway
`SecurityPolicy` that checks an API key header. The route only exposes the
client APIs (`/v1/` and `/workflows/`); `/metrics`, `/pools` and the other
operational endpoints stay in the cluster. If you publish it some other way,
put your own authentication in front of it. The dispatcher talks to Redis
without authentication or TLS; keep Redis private to the cluster.

**What is kept.** With the jobs API on, every prompt, input image and output
is stored in the images bucket, with no lifecycle rule in this repository: it
is kept until you delete it. In Redis, job records expire an hour after they
complete (a day after they fail, time out or are cancelled), and the job
events stream is capped at about 100,000 events, which also hold prompts. Set
a bucket lifecycle rule, and a stream length, that fit your data.

**Hardening added for publication.** The code as we ran it passed
caller-supplied values into the `deploy-workflow` shell script, and checked
workspace names on only one of three paths. Before release we changed it so
that workflow parameters reach the script only as environment variables;
`deploy_workflow` is opt-in; workspace and workflow names are checked in the
service and Kubernetes layers; the model downloader accepts only https URLs
from allowed hosts, refuses non-public addresses on every redirect, sends the
CivitAI token only to CivitAI and keeps file names inside the models volume;
LoRA promotion accepts only training checkpoints; the ArgoCD permission is
limited to one Application; and the dispatcher no longer connects to a pod a
caller names. The Jobs API's `pin_pod` field is gone, and a native output
fetch with `?pod=` is served only from a pod currently in that workflow's
pool. The platform service refuses cross-origin browser requests on every
route, and its MCP endpoint refuses non-JSON POSTs, which the pinned SDK did
not check. None of this adds authentication.

## A Minimal First Run

To see the core idea working before taking on the rest, run the dispatcher alone with one small
pool: [`gitops/overlays/minimal/`](../gitops/overlays/minimal/). It renders only core Kubernetes
objects (the namespace, the models volume, the dispatcher's Deployment, Service, ServiceAccount and
Role, and two ConfigMaps). It serves one workflow, `t2i-small` (FLUX.2 [klein] 4B, about 18 GiB
peak VRAM by estimate), from one pool of one replica on a 24 GB-class GPU, with the default
scheduler. There is no platform service, training, jobs API, Redis, bucket, gateway or
authentication. We render it in CI; we have not run it on a cluster.

1. **You need** NVIDIA GPU nodes with the GPU Operator (pools are placed by its
   `nvidia.com/gpu.memory` label), a ReadWriteMany storage class, and a registry.
2. **Build and push** the dispatcher and ComfyUI images (`just build dispatcher`,
   `just build comfyui`, then push them; `just push` sets tags in the example overlay, not this one), and set them in the overlay: the `images:` block for the
   dispatcher, and `COMFYUI_IMAGE` in the dispatcher patch for the pool pods. Set
   `storageClassName` in the volume patch.
3. **Apply it:** `kubectl apply -k gitops/overlays/minimal`.
4. **Put the model files on the volume.** `t2i-small` needs the three files listed for it in
   [dispatcher/workflows/README.md](../dispatcher/workflows/README.md#model-files). Without the
   platform service, copy them in from a temporary pod that mounts the `comfyui-models` claim.
5. **Call it** over a port-forward, never a public address:

   ```bash
   kubectl -n comfyui port-forward svc/comfyui-dispatcher 8080:80
   curl -X POST "http://localhost:8080/workflows/t2i-small/prompt?wait=true" \
     -H "Content-Type: application/json" \
     -d '{"inputs": {"4": {"text": "a lighthouse on a cliff at dusk"}}}'
   ```

   The first request loads the model and can take a minute or more. Fetch the image with
   `GET /workflows/t2i-small/output/<filename>`, using the file name in the response. With the
   jobs system off the response does not name the pod, which is safe here only because the pool
   has one replica.

Delete it with `kubectl delete -k gitops/overlays/minimal`. That deletes the `comfyui` namespace
itself and everything in it, including the models volume, not just the demo's objects, so run the
minimal overlay only on a scratch cluster or where that namespace is dedicated to it. The GPU node
goes away only if your cluster scales GPU nodes down.

## Steps

The full deployment is the example overlay, [`gitops/overlays/example/`](../gitops/overlays/example/):
the setup we ran on tcluster, kept as a record, with our values replaced by placeholders. It
includes the public dispatcher route and needs every controller in the table below.

1. **Check the prerequisites** in the table below. The **Required** rows
   must exist on your cluster before anything works.
2. **Build and push the images** to a registry your cluster can pull from:
   `REGISTRY=ghcr.io/your-org just push all` builds the five images with
   podman, pushes them, and writes the new tags into the overlay. Log in to
   the registry first (`just ecr-login` for Amazon ECR).
   [`examples/ci-argo/`](../examples/ci-argo/) is the in-cluster
   Argo Workflows + BuildKit build we used instead.
3. **Edit the overlay.** Set every value in
   [`gitops/overlays/example/values.yaml`](../gitops/overlays/example/values.yaml)
   and the `images:` block in its `kustomization.yaml`. Kustomize
   `replacements` copy each value into the manifests that use it, so each
   value is set once.
4. **Apply it:** `kubectl apply -k gitops/overlays/example`, or point one
   ArgoCD Application at that directory. `just validate` renders it without
   applying.
   [`examples/argocd/application.yaml`](../examples/argocd/application.yaml)
   is that Application. It says how to take the shared models PVC out of
   ArgoCD first, because ArgoCD reports a bound PVC as out of sync.
   [`examples/argocd/as-ran.yaml`](../examples/argocd/as-ran.yaml) is the
   setup we actually ran: four Applications, one per deployment boundary.
5. **Add workflows.** Put workflow files in `dispatcher/workflows/` (see its
   README), point `warmupOverrides` in `gitops/production/pool-config.yaml`
   at them, regenerate the ConfigMap with `just sync-workflows`, and apply
   again. The dispatcher hot-reloads workflows and pool config.

Everything runs in the `comfyui` namespace. The platform service hardcodes
that name (`platform-service/internal/k8s/client.go`), so keep it.

## What the Platform Needs

Status:

- **Required**: the platform does not work without it.
- **Feature**: one feature needs it; the rest works without it.
- **Optional**: tcluster provides it, but you can leave it out or use
  anything equivalent.

"Setting" names the key in `values.yaml`, the env var it sets, or the file
you edit when there is no single value.

| # | Capability | Status | On tcluster | On another cluster | Setting |
|---|---|---|---|---|---|
| 1 | **GPU nodes.** Pods that request `nvidia.com/gpu` land on a node with drivers and the device plugin. | Required | EKS GPU node groups and the NVIDIA GPU Operator | Any NVIDIA device plugin setup. Nodes must be `amd64`; pool pods select `kubernetes.io/arch: amd64`. | None |
| 2 | **GPU memory labels.** Nodes carry `nvidia.com/gpu.memory` (MiB). Pool pods get a hard node affinity on a VRAM range from the workflow's declared peak. | Required | GPU Operator (GPU Feature Discovery) | GPU Operator or Node Feature Discovery with GFD, or label nodes by hand: `kubectl label node <n> nvidia.com/gpu.memory=<MiB>`. The UI's GPU count reads `nvidia.com/gpu.product`. | `resources.peak_vram_mib` in each workflow's `.meta.json`. A pool is placed on GPUs with at least `peak` and less than `2 x peak` MiB. |
| 3 | **GPU from zero.** A pending GPU pod eventually gets a node; idle GPU nodes go away. | Optional | Cluster Autoscaler on zero-sized GPU node groups | Karpenter, or fixed GPU nodes (then nothing scales). | Pool sizes: `poolClassDefaults` in `pool-config.yaml`; `policy: none` drains every pool. Pool pods prefer nodes labelled `eks.amazonaws.com/capacityType` `CAPACITY_BLOCK` or `ON_DEMAND`; without that label the preference does nothing. |
| 4 | **GPU sharing by priority.** `schedulerName: kai-scheduler`, a `kai.scheduler/queue` label and a PriorityClass decide who gets scarce GPUs. | Optional | KAI Scheduler with queues and PriorityClasses `critical` and `standard` | The default scheduler. Without KAI you lose priority between production pools and dev instances. | Pool pods: `pool-scheduler` (`POOL_SCHEDULER=kai` or `default`). Dev instances and Argo steps: edit `schedulerName`, `priorityClassName` and the queue label in `gitops/platform/templates/deployment.yaml` and `gitops/platform/training/*.yaml`. Preemptible nodes: `pool-tolerate-preemptible` (`POOL_TOLERATE_PREEMPTIBLE`) for pools; the `node.jamandtea.net/preemptible` toleration in the same template files for the rest. |
| 5 | **Shared model cache.** One ReadWriteMany volume of model weights (`comfyui-models`), mounted by pool pods, dev instances, training and downloads. | Required | EFS through a dynamic StorageClass | Any ReadWriteMany StorageClass: NFS, Filestore, Azure Files, CephFS. | `storage-class` (PVC in `gitops/shared/shared-models-pvc.yaml`, and `STORAGE_CLASS` on the platform service, which creates the PVC at startup if it is missing). Size: 200Gi in the PVC, `SHARED_MODELS_SIZE` for the startup fallback. |
| 6 | **Workspace volumes.** A dynamically provisioned ReadWriteMany volume per workspace. | Feature (dev instances) | EFS | Same StorageClass as row 5. | `storage-class` (fills `{STORAGE_CLASS}` in `gitops/platform/templates/pvc.yaml`); size 50Gi in that file. |
| 7 | **Object storage.** S3 API access from pods for datasets, training checkpoints and job outputs. | Required (datasets, training, jobs API) | S3, with pod credentials from EKS IRSA | An S3-compatible store such as MinIO, with credentials in a Secret mounted as `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` and `AWS_ENDPOINT_URL`. Untested: both AWS SDKs read `AWS_ENDPOINT_URL`, but path-style addressing may need more. | `datasets-bucket` (`S3_BUCKET`, and the `datasets-bucket` parameter of the training templates), `images-bucket` (`IMAGES_BUCKET`, job inputs and outputs; required when the jobs API is on, and the dispatcher refuses to start without it), `aws-region`, and `dispatcher-role-arn`, `platform-role-arn`, `training-role-arn` (IRSA annotations; remove them for other credentials). |
| 8 | **Batch and training jobs.** Argo Workflows CRDs; WorkflowTemplates request GPUs like any pod. | Feature (LoRA training, captioning, model downloads, `deploy_workflow`) | Argo Workflows | Install Argo Workflows. Argo cannot template resource quantities, so there are four training templates, one per GPU count. | `ARGO_NAMESPACE` on the platform service (the overlay uses `comfyui`, where the templates live). |
| 9 | **Secrets.** `ExternalSecret` objects resolve against a `ClusterSecretStore`. | Optional | External Secrets Operator backed by Pulumi ESC | Plain Secrets: delete the four `*secret*.yaml` files from the kustomizations and create `hf-secrets` (`HF_TOKEN`), `model-download-secrets` (`CIVITAI_API_TOKEN`), `github-credentials` (`GITHUB_USER`, `GITHUB_TOKEN`) and `gateway-api-key` (`default`) yourself. | `secret-store`; the `remoteRef.key` paths in each ExternalSecret. |
| 10 | **Private access.** A Service gets a stable private hostname. | Optional | Tailscale operator (`loadBalancerClass: tailscale`) | Any internal LoadBalancer or Ingress, or `kubectl -n comfyui port-forward svc/comfyui-platform 8090:80`. | `platform-private-hostname` (Tailscale hostname of the platform service). For another LoadBalancer, edit `gitops/platform/service/service.yaml` and `gitops/platform/templates/service.yaml`; the platform service then reports a dev instance's URL from the Service's load-balancer address. |
| 11 | **Public routes with auth.** Gateway API `HTTPRoute`s on a shared Gateway, with API-key auth by policy. | Feature (public dispatcher API) | Envoy Gateway with a `SecurityPolicy`, cert-manager, external-dns | Any Gateway API implementation plus your own auth, an Ingress, or no public route at all (in-cluster clients use `http://comfyui-dispatcher.comfyui`). | `public-hostname`, `gateway-name`, `gateway-namespace`, `external-api-url` (`EXTERNAL_API_URL`, the URL the platform shows to users). `gitops/production/gateway/security-policy.yaml` is Envoy-specific; remove it with any other gateway. |
| 12 | **Redis.** One Redis endpoint. | Feature (the Jobs API, `/v1/jobs`) | Amazon ElastiCache | Any Redis 6.2 or later (the reaper uses `XAUTOCLAIM`), in-cluster or managed. The client sets only an address (no password or TLS), so keep Redis on a private network and restrict access with NetworkPolicy or security groups. Redis also holds the job events stream (`jobs:events`) that `evals` harvests from. | `redis-endpoint`, `redis-port` (`REDIS_ENDPOINT`, `REDIS_PORT`), and `ENABLE_JOBS_API`. Without Redis the native `/workflows/...` and OpenAI-compatible `/v1/images/...` endpoints still work. |
| 13 | **Experiment tracking.** An MLflow tracking server. | Feature (training metrics, the LoRA list) | MLflow | Any MLflow 3.x. Without it training still runs, but `training_metrics` is disabled and `list_loras` returns an error, because LoRAs are listed from the MLflow model registry. | `mlflow-tracking-uri`, `mlflow-ui-url` (platform service and training templates). |
| 14 | **Metrics and traces.** `ServiceMonitor` CRDs are scraped; an OTLP endpoint takes traces. | Optional | Prometheus Operator CRDs and Grafana Alloy | Prometheus Operator, or no monitoring. Remove `dispatcher/servicemonitor.yaml` from `gitops/production/kustomization.yaml` if the CRD is missing. | `otel-traces-endpoint` (`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`). The dispatcher keeps running if tracing fails to start. |
| 15 | **Images.** A registry the cluster can pull from. | Required | Amazon ECR; in-cluster BuildKit builds driven by Argo | Any registry, such as GHCR. Add `imagePullSecrets` yourself if it is private. | The `images:` block in the overlay's `kustomization.yaml`, plus `comfyui-image` (the ComfyUI image for pool pods and dev instances is passed as an env var). |
| 16 | **Delivery.** GitOps sync of the app's manifests. | Optional | ArgoCD | `kubectl apply -k gitops/overlays/example`. | `argocd-app` (empty skips the refresh), which must match the Application name; see [`examples/argocd/`](../examples/argocd/). The `deploy_workflow` MCP tool (off unless `enable-deploy-workflow` is `"true"`) commits workflows to git: set `repo-url`, `git-branch`, `git-user-name`, `git-user-email`. Without GitOps, edit the `comfyui-workflows` ConfigMap directly; the dispatcher reloads it. |
| 17 | **LLM access.** One OpenAI-compatible URL. | Not used by this platform | Bifrost in the companion distribution | No LLM gateway is required for the platform. | None. |

### Tailscale in Your Organization

The operator is a cluster prerequisite, not installed by this repository. Register it with your
own tailnet and supply its credentials there; no Jam & Tea credentials or tailnet are needed.
The companion distribution's Tailscale guide covers operator setup.

Set `platform-private-hostname` in `values.yaml`. The platform Service and the dev-instance
Service template both request `tailscale.com/tags: tag:k8s`; change that annotation in
`gitops/platform/service/service.yaml` and `gitops/platform/templates/service.yaml` to tags your
operator can assign. Dev-instance hostnames use `comfyui-{WORKSPACE}` in the latter template;
choose a prefix that will not collide with other services in your tailnet. Set `mlflow-ui-url`
to your own hostname as well.

Define tag ownership and grants in your own tailnet policy. Restrict who can reach the platform
and each dev instance: these services can read/write files and start GPU work, and have no
application login or per-user authorization. Validate access from allowed and denied identities
before inviting users. Tailnet membership alone is not a suitable access rule for every team.

For a different private-access mechanism, replace the LoadBalancer class and Tailscale
annotations in both Service files, then render the overlay. A port-forward is useful for initial
checks; it does not replace a shared access policy. None of these changes requires operating the
original cluster.

### Labels and names that stay as they are

- The label and annotation prefixes `comfyui.jamandtea.net/`,
  `tcluster.jamandtea.net/` and `node.jamandtea.net/` are only names. Nothing
  outside this repo has to recognise them.
- The dispatcher labels pool resources with tcluster's workload label schema
  (`tcluster.jamandtea.net/cluster=dev`, `component=inference`,
  `gpu-workload=true`). The values are constants in
  `dispatcher/internal/k8s/resources.go`; the overlay's `labels:` block sets
  the `cluster` and `environment` labels on everything else.
- Pool pods request 2 CPU and 16-24 GiB of memory, and use `/system_stats` as
  their readiness probe. Both are constants in the same file.

## Model Licenses

No model weights ship with this repo. The platform downloads them at run time
(the `download_model` MCP tool, or the trainer) from Hugging Face or CivitAI,
and you are responsible for each model's license. Qwen-Image and
Qwen-Image-Edit are Apache-2.0. FLUX.1 [dev] is under a non-commercial
license. The JoyCaption captioner publishes no license of its own and is built
on Llama 3.1, so check its terms before using auto-captioning.

The ComfyUI container image built from `containers/comfyui/` contains
ComfyUI and several custom nodes under GPL-3.0. Publishing that image carries
GPL-3.0 obligations; this source repo does not.
