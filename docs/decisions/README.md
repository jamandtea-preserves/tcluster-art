# Design Decisions

This directory holds the platform's design records and two incident write-ups, written while the
platform was in use between March and June 2026. Each design record states a problem, the options
considered, what was decided and, where it got that far, how it was built.

The records are frozen at the June 2026 snapshot. Each one opens with a status banner saying what
was built, what was designed but not built, and what replaced it. Task lists are kept as they were:
open items were not carried out. At the snapshot no pools were running: on 2026-06-18 the production
pool policy was set to `none` and every pool was drained.

## How to Read These Records

People and AI coding agents wrote these records together while the platform was in use. Read them
with three things in mind:

- **Not every claim was checked.** A record may state a VRAM figure, a timing, a version or the
  behaviour of ComfyUI or another project as fact when it was an agent's reading at the time. Some
  of those readings were wrong, and the records keep them as written.
- **Not every proposal was acted on.** Agents proposed more than we built. The status banner on
  each record says what was implemented; open tasks were not carried out.
- **The decisions are not the point.** We publish these records as an example of how a small team
  worked with AI to build and run a GPU platform in 2026: how a question became a written proposal,
  how options were weighed, and how the record was left when plans changed.

The records were shortened and rewritten for publication from originals in a private repository.
Where the published platform does something differently from what ran, a section marked "added for
publication" says so.

## Numbering

The numbering has gaps. Four documents from the original set were not published: 009 (early notes
on the LoRA training UI, which 011 calls an earlier unpublished note), 016 (research on hosted
inference vendors, specific to the game the platform served) and two planning documents (003a and
004a). There are two records numbered 003, as in the original.

## Documents

| Doc | Title | Status at snapshot |
|---|---|---|
| 001 | [Workspaces, Dev Instances and a Shared Model Volume](001-comfyui-platform.md) | Implemented (per-workflow endpoints superseded; idle-GPU watchdog not built) |
| 002 | [A Dispatcher in Front of Shared ComfyUI Pools](002-dispatcher-architecture.md) | Superseded by 004 |
| 003 | [Platform Service + LoRA Training](003-lora-training.md) | Implemented (trainer replaced by 008; registry moved to MLflow in 011; MCP prompts not built) |
| 003 | [OpenAI-Compatible Image API Adapter](003-openai-image-api-adapter.md) | Implemented |
| 004 | [Next-Generation Dispatcher](004-next-gen-dispatcher.md) | Implemented (KEDA autoscaling not built) |
| 005 | [Workflows Tab & Pool Status UI](005-dispatcher-playground-ui.md) | Implemented (Native-mode submit is a placeholder) |
| 006 | [Shared Custom Nodes for Production Pools](006-shared-custom-nodes.md) | Implemented (option A; lockfile and pinned node commits not built) |
| 007 | [Leaving ai-toolkit, and Why We Stopped Vendoring the Diffusers Example Scripts](007-diffusers-training-backend.md) | Superseded by 008 |
| 008 | [Library-Use LoRA Trainer Refactor](008-library-use-trainer-refactor.md) | Implemented (verification plan not carried out as written) |
| 010 | [Job-Oriented Dispatcher API](010-jobs-api.md) | Implemented (Phases 1 and 2; outbox forwarder and legacy migration not built) |
| 011 | [LoRA Training UX v2](011-lora-training-ux-v2.md) | Implemented (checkpoint artifacts, stage UI and LoRA deletion not built) |
| 012 | [Named, Typed Workflow Outputs](012-structured-workflow-outputs.md) | Designed, not built |
| 013 | [LoRA Trainer Fixes and Improvement Backlog](013-lora-training-improvements.md) | Designed, not built (bug fixes landed; most of the backlog open) |
| 014 | [Pin Output Fetches to the Pod That Produced Them](014-dispatcher-output-integrity.md) | Implemented (follow-ups not built) |
| 015 | [Queue Resilience: Deadlines, Back-Pressure and Pool Classes](015-dispatcher-queue-resilience.md) | Designed, not built (pool split and pool classes landed) |
| 017 | [Pool Strategy Improvements](017-pool-strategy-improvements.md) | Implemented (TC-017-05, multi-workflow warmup and automated profiling not built) |
| - | [Metrics and Traces for the Dispatcher and Platform Service](observability.md) | Implemented (Phase 1 only) |

## Incident Write-ups

| Write-up | Title | Status at snapshot |
|---|---|---|
| 2026-04-23 | [Silent Warmup Failures and Lowest-IP Routing](rca-2026-04-23-warmup-and-routing.md) | Implemented (per-job VRAM snapshot and periodic re-warm not built) |
| 2026-04-29 | [Moving Pools to a New GPU Generation](rca-2026-04-29-gpu-fleet-migration.md) | Implemented (pools drained 2026-06-18) |
