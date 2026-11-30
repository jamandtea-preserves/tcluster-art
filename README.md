# tcluster-art

**tcluster-art (tart for short) is a self-hosted platform that turns [ComfyUI](https://github.com/Comfy-Org/ComfyUI) workflows into image
APIs on a [Kubernetes](https://kubernetes.io/) cluster.** 

This project was developed by [Jam & Tea Studios](https://jamandtea.studio) and is snapshot
release of June 2026. Consider it "archived", though you're welcome to fork it. tcluster-art
ran on Jam & Tea's [tcluster](https://github.com/jamandtea-preserves/tcluster) EKS cluster
and therefore makes some assumptions about the operating environment.

tcluster-art is not a hosted service, nor a turnkey product, but [docs/deploying.md](docs/deploying.md)
gives you a fighting chance of running it on your own cluster if you choose to fork it. We
recommend treating the project as a reference implementation rather than deploying it directly. Fork it, point your AI coding agents at it, and customize it for your needs.

![The platform's web UI: tabs for Instances, Models, Datasets, LoRA Training, Workflows and MCP; a workspace and its running ComfyUI dev instance.](docs/images/ui-instances.png)

*The platform's web UI in April 2026, when we called it the J&T ComfyUI Platform: a workspace and
its running ComfyUI dev instance. Screenshots here are from an internal walkthrough.*

**Review and update every service and build dependency before deploying.** This release preserves
the source snapshot; it has not received a full dependency upgrade. Some image build inputs still
float, so rebuilding today does not reproduce the original running images. See
[the snapshot policy and validation limits](docs/snapshot.md).

Not affiliated with or endorsed by [Comfy Org](https://www.comfy.org/). ComfyUI is a trademark of its owners; this project uses ComfyUI and describes how we ran it.

## What's in It

![tcluster-art architecture: people and coding agents use the platform service, which runs ComfyUI dev instances and training jobs; game clients call the dispatcher, which serves warm ComfyUI pools and records every job; the evals harness harvests and replays those jobs and logs to MLflow; all on a Kubernetes cluster this repository does not provide.](docs/images/architecture.svg)

- **A dispatcher** ([Go](https://go.dev/)) that reads a folder of ComfyUI API-format workflows, fingerprints each one
  by its base model, and groups them into GPU pools. Workflows that share a base model share a
  pool, so a new [LoRA](https://arxiv.org/abs/2106.09685) or prompt variant doesn't need a new GPU. Each pool is placed on a
  GPU within a range set by its declared peak VRAM (a bit of a hack: we sometimes set the value
  to steer a pool onto a GPU type), warmed, and served three ways: ComfyUI's native
  API per workflow (what the game used in the end), an async jobs API with idempotency keys (what
  the evals harness used, and what the native API runs on when jobs are on), and
  [OpenAI-compatible](https://developers.openai.com/api/reference/resources/images) `/v1/images/generations` and `/v1/images/edits` (an early abstraction we
  moved away from; still included).
- **A platform service** (Go) with a REST API, a web UI and an [MCP](https://modelcontextprotocol.io/) server, so people and coding
  agents can create per-user ComfyUI dev instances, manage datasets and models, train LoRAs, and
  promote workflows to the dispatcher.
- **LoRA training** on [Argo Workflows](https://argoproj.github.io/workflows/): captioning, training
  ([diffusers](https://github.com/huggingface/diffusers), [Qwen-Image](https://github.com/QwenLM/Qwen-Image)
  and other families), [MLflow](https://mlflow.org/) tracking, and registration to the shared model volume.
- **A model downloader** for [Hugging Face](https://huggingface.co/) and direct URLs into a shared read-write-many volume.
- **An evals harness** ([evals/](evals/)) that replays real requests, or a hand-written prompt set,
  across workflows and OpenAI-compatible image endpoints, for side-by-side human review.
- **Example workflows** on openly licensed models ([dispatcher/workflows/](dispatcher/workflows/)).

| Testing a deployed workflow from the UI | What agents could do through MCP |
|---|---|
| ![A workflow test in the platform UI: negative prompt, size and quality fields, a Generate button, 83.2 s, and the generated image of a jar of jam.](docs/images/ui-workflow-test.png) | ![The MCP tab's list of tools: instances, workspaces, GPU summary, datasets, captions, training, LoRAs, models, downloads and endpoints.](docs/images/ui-mcp-tools.png) |
| The first request to a cold pool took 83 s; warm requests took about five or six seconds. Pools were not pre-warmed yet; warmup was added later that month. | The MCP tools in April 2026. More followed, including pool management, image generation and deployment. |

## How a Request Flows

Here is an example of what happens when a client, such as a game, calls the tcluster-art dispatcher
API, using the job system underneath:

1. A client calls `POST /workflows/{name}/prompt?wait=true` with overrides for a few node inputs,
   such as the prompt text and a seed. It never sends the workflow graph: the dispatcher holds the
   workflows, loaded from git.
2. The dispatcher records the request as a job in [Redis](https://redis.io/) and finds the workflow's pool, the warm
   ComfyUI pods for its base model.
3. A worker inside the dispatcher picks the least-loaded pod in that pool, applies the overrides,
   and queues the workflow on that pod's ComfyUI.
4. When the image is done, the call returns its file name and the pod that produced it. The client
   fetches the image from that same pod (`?pod=`), because file names repeat across pods.
5. The job's inputs and outputs are copied to object storage and its events go to a Redis stream,
   which the evals harness later harvests and replays. Metrics go to [Prometheus](https://prometheus.io/).

The other two APIs use the same machinery. The jobs API (`/v1/jobs`) takes the files, an
idempotency key and a deadline in one request; the evals harness used it. The OpenAI-shaped
endpoints map a prompt, size and seed onto a workflow through its `.meta.json` and return the image
in OpenAI's response shape. See the [dispatcher guide](docs/guides/dispatcher.md#using-the-api).

## Why We Built It (Storytime Below)

Yeah... good question. The honest answer is that one night I (Aaron Farr) got fed up enough that
I opened up a terminal with [Claude Code](https://claude.com/product/claude-code) and started vibing... 

But the deeper reason is two-fold:

1. Product requirements. At the time, Jam & Tea was prototyping an advanced AI-native game with a
client and we needed the control and flexibility required to explore the frontier of on-demand
generated AI images.
2. Our team. We experienced a lot of friction getting our team equipped with ComfyUI.

**The product.** We had a project that required generating images on demand for
video games: a player plus some game state produces an image, in real time, not
in a batch. We prototyped with hosted services, among them [Nano Banana](https://aistudio.google.com/docs/image-generation) (Google
Gemini), [Leonardo](https://leonardo.ai/), [fal.ai](https://fal.ai/) and [Krea](https://www.krea.ai/), and for prototyping they were great. But we
wanted to understand the full possibility space, not only what one provider
offered: what a feature would really take, both in capability and in operational
complexity. A real-time game puts production demands on a third-party dependency
(uptime, latency, how complex an image you can generate, and how many), and you
have to check what each provider gives you against your own requirements. We
also expected to need a custom style, which meant training a LoRA and iterating
on it. Our artists had trained with Krea and had good results, but Krea was
harder to consider as a dependency for a real-time game. And some of what we
needed necessitated a full generative workflow, not a single API call.

So we wanted to know what was possible if we controlled everything end to end.
That gave us a frontier to compare the hosted services against. For what it's
worth, fal.ai and Leonardo provide almost everything we needed at the time; the
trade-offs are more involved than we will go into here. ComfyUI was the obvious
tool for that end-to-end control: well established, with good guides, and a few
of us roughly knew it. Once we had it, the number of knobs mattered:
fine-tuning, serving specific models, and keeping GPUs warm and models hot to
control latency. We pushed that as far as we could.

**The people.** Our team was mixed: experienced engineers who understood
generative AI; engineers who had never worked with generative art or ComfyUI;
concept artists who had learned generative AI through Krea but found ComfyUI far
more technical; and game designers who were comfortable with AI agents but were
not generative AI art experts. We tried installing ComfyUI on everyone's machine,
across Macs, Linux and Windows laptops with very different GPUs, and could not
get a consistent setup. We tried [RunComfy](https://www.runcomfy.com/) and other hosted ComfyUI services and
found friction: you still had to understand ComfyUI, manage credits, and wait
for an instance to start.

One night, after yet more trouble with local ComfyUI installs, I thought: we
have a cluster, [tcluster](https://github.com/jamandtea-preserves/tcluster). I
should be able to start ComfyUI instances on demand there, turn the GPUs on and
off as needed, and give everyone a friendly URL for developing workflows. I
started Claude Code, and that night the first version was written and deployed.
Within a week the first major version of the platform was done.

**Agents first.** Only a couple of people on the team were familiar with ComfyUI
workflows, so the next step was an MCP server, so that agents could write
workflows themselves and work the platform. Someone could ask for an image that
does this, and an agent would build a workflow and run it; or ask for a starting
workflow for a feature in the game, then iterate on it alongside the game,
commit it and get live results. Generative art became part of the same
development workflow as everything else, and that was a major unlock. In the end
few people ever opened the ComfyUI web interface; most talked to agents and
looked at the results, and now and then someone with more expertise loaded a
workflow to edit it. The same was true of LoRA training.

**Serving.** For the game itself we put an API layer over ComfyUI, because we
did not expect game developers to send a ComfyUI workflow over the wire, which
is how ComfyUI's own API works. We wanted it to feel like calling Nano Banana or
a large language model, so we built an OpenAI-compatible endpoint. We later
walked away from that: the abstraction breaks down. The game moved to the
dispatcher's native per-workflow endpoints, and we put a jobs system underneath
them so that every request had an ID, its inputs and outputs were captured, and
its upload, prompt and download all reached the same pod. The endpoint is still
in the code; nothing retired it.

**Evals.** As we tuned LoRAs and changed the game, we wanted reference prompts
run through our workflows: these were the images at this build; now we have
changed something, so rerun them and compare, then hand the results to an art
director. Our evals only got so sophisticated, but they became critical. Without
them we would have been flying blind.

## What It Needs

A Kubernetes cluster with NVIDIA GPU nodes, a read-write-many storage class, an S3-compatible
bucket and a container registry. Optional pieces turn on more features: Argo Workflows (training),
[KAI Scheduler](https://github.com/kai-scheduler/KAI-Scheduler) (priority between pools and dev
instances), Redis (the jobs API), MLflow, a [Gateway API](https://gateway-api.sigs.k8s.io/)
implementation (public routes), [Tailscale](https://tailscale.com/) (private access),
[External Secrets](https://external-secrets.io/) and the
[Prometheus Operator](https://prometheus-operator.dev/). [docs/deploying.md](docs/deploying.md) lists each one as required, feature or optional,
with the substitute and the setting to change.

We ran it on [tcluster](https://github.com/jamandtea-preserves/tcluster), our [EKS](https://aws.amazon.com/eks/) distribution for
AI/ML work, which provides all of the above. This platform is the worked example of an
application on that distribution.

**Neither the platform service nor the dispatcher has authentication of its own.** It was built to
be internal: we only ever reached it inside our tailnet, or as a backend to another project with
access restricted at the cluster and cloud layer. Keep it on a private network or behind an
authenticating gateway. [docs/deploying.md](docs/deploying.md#before-you-start-access) says what a
caller can do and what we hardened for publication.

## Repository Map

```
dispatcher/         Go: pools, fingerprinting, native, jobs and OpenAI-compatible APIs
  workflows/        example workflows (.json, .meta.json, .warmup.json)
platform-service/   Go: REST API, MCP server, web UI; dev instances, datasets, training, models
containers/         ComfyUI base image, trainer, downloader
gitops/             Kustomize: shared, platform, production; overlays/example holds every setting,
                    overlays/minimal is a dispatcher and one small pool
evals/              the evals harness (its own Go module and README)
examples/ci-argo/   building images in-cluster with Argo Workflows and BuildKit
examples/argocd/    ArgoCD Applications: one for this layout, and the four we ran
scripts/            sync-workflows.py (regenerates the workflows ConfigMap), a perf report
docs/               deploying, guides, decision records
flake.nix, justfile the toolchain and the commands
```

## Reading Order

1. [docs/deploying.md](docs/deploying.md)
2. [docs/guides/dispatcher.md](docs/guides/dispatcher.md), then
   [docs/decisions/002](docs/decisions/002-dispatcher-architecture.md) and
   [017](docs/decisions/017-pool-strategy-improvements.md) for why pools work the way they do.
3. [docs/guides/lora-training.md](docs/guides/lora-training.md)
4. [evals/README.md](evals/README.md)

## Licenses

The code is Apache-2.0 ([LICENSE](LICENSE), [NOTICE](NOTICE)). ComfyUI and several of the custom
nodes the container image installs are GPL-3.0; they are fetched at build time, not included
here, but a built image is a GPL aggregate. Model weights carry their own licenses; the example
workflows use openly licensed models, listed in
[dispatcher/workflows/README.md](dispatcher/workflows/README.md). Check each model's license before
you use it.

## Status and Provenance

An archive. Nobody monitors issues or reviews pull requests. Source versions are retained from the
June 2026 snapshot, with floating build inputs disclosed in [docs/snapshot.md](docs/snapshot.md).
Placeholders such as `example.com`, `your-org` and `your-bucket-*` mark everything you would have
to supply. No container images or model weights are published: you build the images yourself and
fetch the weights under their own licenses.

Built at Jam & Tea Studios in 2026 by J Aaron Farr, the Jam & Tea engineering team and its
contractors, with Claude Code, and released by Jam & Tea Studios, Inc. under the Apache License
2.0.

## Related Projects

tcluster-art is one studio's platform, kept as it was. If you want to run something similar, these
open-source projects cover parts of the same ground and are actively developed. Checked in
November 2026.

### Running ComfyUI for a Team

- **[ComfyUI on EKS](https://github.com/aws-samples/comfyui-on-eks)** (AWS Samples). ComfyUI on
  Amazon EKS with GPU nodes that scale to zero and models synced from S3. AWS only, and it stops at
  running ComfyUI: no per-user workspaces, API layer, training or evals.
- **[ComfyUI on OpenShift](https://github.com/redhat-et/comfyui-on-openshift)** (Red Hat Emerging
  Technologies). One shared GPU pool for a team, with single sign-on, a queue, scale-to-zero and
  per-user quotas and cost reports. Stronger than tcluster-art on authentication and cost tracking;
  small and early.
- **[SwarmUI](https://github.com/mcmonkeyprojects/SwarmUI)**. A web UI and API that drives one or
  more ComfyUI backends. A friendlier front end than ComfyUI's own, rather than a cluster platform.

### Serving ComfyUI as an API

- **[comfyui-api](https://github.com/SaladTechnologies/comfyui-api)** (Salad Technologies). Runs
  next to each ComfyUI and turns it into a stateless API, with webhooks, cloud storage for outputs,
  a model cache and warmup. It serves one replica; pooling and routing across replicas, which the
  dispatcher does, sit above it.
- **[comfy-api-proxy](https://github.com/Comfy-Org/comfy-api-proxy)** (Comfy Org). Puts Comfy
  Org's jobs-and-assets API in front of a self-hosted ComfyUI, so clients of Comfy Cloud can call
  your own servers.

### Agents and MCP

- **[comfy-mcp](https://github.com/Comfy-Org/comfy-mcp)** (Comfy Org). An MCP server for a local
  ComfyUI. Dual-licensed (AGPL-3.0 or commercial).
- **[comfyui-mcp](https://github.com/artokun/comfyui-mcp)**
  ([docs](https://comfyui-mcp.artokun.io/docs)). An MCP server plus an agent panel inside ComfyUI
  that edits workflows, with any LLM. Agents work on one ComfyUI, where tcluster-art's MCP server
  also manages instances, training and deployment.

### Training LoRAs

- **[AI Toolkit](https://github.com/ostris/ai-toolkit)**. A trainer with a web UI and a command
  line. Our trainer started on it and moved to diffusers in April 2026, when we needed multi-GPU
  training it did not yet support.
- **[SimpleTuner](https://github.com/bghira/SimpleTuner)**. A trainer with a web UI and multi-GPU
  support; its experimental server mode, with workers and single sign-on, comes closest to
  tcluster-art's training service. AGPL-3.0.
- **[sd-scripts](https://github.com/kohya-ss/sd-scripts)**. The command-line training scripts many
  other trainers build on.

### Reviewing Generated Images

- **[comfybench](https://github.com/Cyberschorsch/comfybench)**. Fixed prompt sets and parameter
  sweeps over ComfyUI workflows, with a versioned gallery and side-by-side rating in the browser.
  The closest match to our evals harness, though it starts from written prompts rather than
  harvested requests. Very new.
- **[Label Studio](https://github.com/HumanSignal/label-studio)** ([site](https://labelstud.io)). A
  general annotation tool that can be set up for pairwise review of images. Not specific to image
  generation.
