# Lessons

Below is a collection of lessons generated from developing tcluster-art. Yes,
this list was drafted by Claude Code (but not this intro!). We fed incident
reports, commit logs, notes and ideas into Claude to generate this list. If you
have specific questions, feel free to reach out to Aaron Farr directly at
<farra@apache.org> or on [LinkedIn](https://www.linkedin.com/in/jaaronfarr/).

One lesson I hope people take away is that while managing your own ComfyUI platform
is non-trivial, it may also not be as difficult as it appears (definitely with the
assistance of AI coding agents). If you want to push the boundaries of what's possible,
you may need the level of control allowed when self-hosting workflows and models.

There's also a large gap in what I would consider "production grade" open source 
image generation platforms. tcluster-art intends to point the community in a direction
that may change that.

## People and Agents

**Make the platform legible to agents first.** Only a couple of people on the team knew ComfyUI
workflows. The MCP server arrived about two and a half weeks after the first version, and from then
on most of the team worked through agents: asking for an image or a starting workflow, iterating
on it alongside the game, committing it and getting live results. Few people ever opened the
ComfyUI web interface; it stayed useful for the few who edited workflows by hand. In a walkthrough
for the team in April 2026, the advice was already: "if you're not that familiar with ComfyUI, I
recommend trying out the MCP server."
([README](../README.md#why-we-built-it-storytime-below), `platform-service/internal/mcp/tools.go`)

**Local installs do not scale across a mixed team.** Macs, Linux and Windows laptops with very
different GPUs gave us no consistent setup. Hosted ComfyUI services still required people to
understand ComfyUI, manage credits and wait for instances. On-demand instances on a shared cluster,
each with a friendly URL, removed that friction. ([README](../README.md#why-we-built-it-storytime-below),
[001](decisions/001-comfyui-platform.md))

**Without evals you are flying blind.** Rerunning a fixed set of prompts through the workflows after
every LoRA, model or workflow change, and handing the results to an art director, was how we knew
whether the art was improving or regressing. Our evals only got so sophisticated; they were still
critical. ([evals/README.md](../evals/README.md))

## API Surface

**Callers should not send workflow graphs.** ComfyUI's own API takes a whole workflow over the wire.
We did not expect game developers to do that, so the dispatcher keeps workflows server-side and
callers send a workflow name and input overrides.
([dispatcher guide](guides/dispatcher.md#using-the-api))

**An OpenAI-shaped image API was the wrong abstraction for us.** We built it so that generating an
image would feel like calling a hosted image model or a large language model. It breaks down once
workflows take several inputs, produce several outputs, or need an image uploaded first. The game
moved to the native per-workflow endpoints; the OpenAI endpoint is still in the code.
([003](decisions/003-openai-image-api-adapter.md), [010](decisions/010-jobs-api.md))

**Give every request an ID and capture it.** The jobs system came from three problems: once a pool
had more than one replica, an upload and the prompt that used it could reach different pods; event
and input/output capture was lossy; and nothing tied a whole request together. With jobs on, the
native endpoints run on the job system too. ([010](decisions/010-jobs-api.md))

**With more than one replica, follow-up requests must go to the replica that did the work,** or
come from shared storage. A same-name file on the wrong replica turned a loud 404 into a silent wrong
image. It happened first on the OpenAI-shaped path and weeks later on the native one.
([014](decisions/014-dispatcher-output-integrity.md))

### How the API Shapes Compare

The hosted rows were checked against each provider's public API documentation on 2026-11-29 and
will drift; the dispatcher rows describe the code at the June 2026 snapshot. Prices are left out.

| API | What the caller sends | Sync or async | How results come back | Input images | Custom models |
|---|---|---|---|---|---|
| ComfyUI server (`/prompt`) | The whole workflow graph | Async: prompt ID, then `/history` or the websocket | Fetched with `/view` from the same server | Uploaded first with `/upload/image` | Whatever is on the server's disk |
| Dispatcher, native (`/workflows/{name}/prompt`) | Workflow name and node-input overrides | `?wait=true`; prompt ID and polling only with the jobs system off (a known gap) | Fetched from the pod that produced it | Uploaded first, to the same pod | Whatever the workflow references on the shared model volume |
| Dispatcher, jobs (`/v1/jobs`) | Workflow name, node-input overrides and files in one multipart request; optional idempotency key and deadline | Async: job ID and polling; cancel with `DELETE` | Stored in object storage, fetched by job ID and index | Sent in the same request | As above |
| Dispatcher, OpenAI-shaped (`/v1/images/generations`, `/edits`) | A model name (the workflow), prompt, size, seed | Sync | `url` or `b64_json`, as in OpenAI's API | Multipart, as in OpenAI's edits API | As above |
| Gemini image models ("Nano Banana") | A model ID, prompt and image settings | Sync (also streaming and batch) | Inline base64 | Inline base64, or the Files API | Not documented |
| fal | An endpoint ID and model-specific JSON. ComfyUI only as your own deployed app, whose callers send the inputs you expose | Queue (polling, server-sent events or webhooks), or sync | URLs on fal's CDN | Uploaded to fal's CDN, a public URL, or a data URI | A LoRA by URL; training endpoints |
| Leonardo | A model ID, prompt and parameters | Async: polling or a webhook | Hosted URLs | Uploaded first, then referenced by ID | Its Elements and your fine-tunes by ID; training through the API not documented |
| Krea | One endpoint per model, model-specific JSON; or the inputs of a node workflow built in Krea | Async: polling or a webhook | URLs | A URL, a data URI or an uploaded asset | LoRA training through the API, then used as a style |

Every hosted service here takes a model ID and parameters, or the inputs of a workflow stored on
its side; only ComfyUI's own server (and Comfy Org's hosted API) takes the whole graph. fal's route
for custom ComfyUI workflows, an app that stores the workflow and exposes only its inputs, and
Krea's node workflows are both close to what the dispatcher does.

## Pools and GPUs

**One pool per base checkpoint.** Workflows that share a base model share a warm pool, so a new LoRA
or prompt variant does not need a new GPU. Mixing base models in one pool cost more than it saved:
swapping weights dominated latency, and co-locating large checkpoints just because they fit caused
allocator fragmentation and out-of-memory errors.
([004](decisions/004-next-gen-dispatcher.md), [015](decisions/015-dispatcher-queue-resilience.md),
[rca-2026-04-29](decisions/rca-2026-04-29-gpu-fleet-migration.md))

**Placing pools by VRAM was a bit of a hack.** Each workflow declares its peak VRAM, and the
dispatcher turns that into a range on the pool's node affinity (more than the peak, less than twice
it). The declared values were sometimes raised or lowered to steer a pool onto a particular GPU
type rather than to match what the work needed. It kept workflows free of instance types, at the
cost of numbers that did not always mean what they said. tcluster's
[lessons](https://github.com/jamandtea-preserves/tcluster/blob/main/docs/LESSONS.md) tell the same
story from the cluster's side. ([rca-2026-04-29](decisions/rca-2026-04-29-gpu-fleet-migration.md),
`dispatcher/internal/pool/`)

**Measure VRAM; leave real headroom.** Early declared peaks were low for every pool, and one sat
within about 100 MiB of a 40 GB card's limit. Under `--highvram`, budget well above the sum of the
model sizes for LoRA patching, activations and allocator overhead.
([015](decisions/015-dispatcher-queue-resilience.md), [017](decisions/017-pool-strategy-improvements.md),
[rca-2026-04-29](decisions/rca-2026-04-29-gpu-fleet-migration.md))

**Cold starts dominate the first request.** In April 2026, before pools were warmed, the first
image from a fresh pool took 83 seconds; later ones took about five or six. Warming each new pod
before it takes traffic was added in mid-April. (An internal walkthrough, 2026-04-06;
[dispatcher guide](guides/dispatcher.md#warmup))

**Background steps must fail loudly.** Two background steps failed silently in the same month. In
early April, auto-captioning a dataset "can somewhat silently fail", and people were asked to report
it by hand; captioning later moved into the training workflow. Then warming up with "the first
workflow in the list" failed silently when that workflow needed an asset. Choose the warmup workflow
on purpose, and make every background step report its outcome where people will see it.
([rca-2026-04-23](decisions/rca-2026-04-23-warmup-and-routing.md))

**A job deadline that counts queue time fails a burst.** An evaluation sweep of 350 jobs timed out
while the pods were healthy and busy, because each deadline started at creation, not execution.
([015](decisions/015-dispatcher-queue-resilience.md))

**Give every object one owner.** A dynamically provisioned PVC gains a `volumeName` once it binds,
so ArgoCD reported the shared models volume out of sync, and a sync tried to clear a field
Kubernetes will not change. One evening in April 2026 went on ignore rules, a separate
Application, and server-side apply. What ended it was taking the PVC out of ArgoCD and having the
platform service create it at startup. Decide up front whether GitOps or a running service owns
each object, especially stateful ones. ([examples/argocd/as-ran.yaml](../examples/argocd/as-ran.yaml))

**Check every compiled extension on a new GPU generation,** not just PyTorch, and use the node
labels the GPU actually reports, not the marketing figure.
([rca-2026-04-29](decisions/rca-2026-04-29-gpu-fleet-migration.md))

## LoRA Training

**Fix bugs before tuning.** A dtype bug mattered more than better captions or hyperparameters.
Bare trigger-word captions overfit, and the learning rate had a cliff.
([013](decisions/013-lora-training-improvements.md))

## Working With Agents

**Most of the platform was written with coding agents.** About 70% of the commits that were not CI
image bumps carry a Claude co-author trailer, as does every commit in the evals harness. A trailer
shows that an agent session took part, not how much it wrote.

**Records written with agents state plans as facts.** Some decision records marked work implemented
when the validation that was supposed to gate it was never recorded; one warned against
`--highvram` five days before it became the default; one treated a GPU as safe without allowing for
LoRA patching, which then ran out of memory. We kept those errors in the published records under a
provenance note. ([decisions/](decisions/))
