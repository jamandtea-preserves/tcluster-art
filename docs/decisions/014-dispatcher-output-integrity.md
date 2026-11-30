# 014: Pin Output Fetches to the Pod That Produced Them

> **About this record.** People and AI coding agents wrote this together while the platform was in use. Not every claim in it was checked, and not every proposal an agent made was acted on. We publish it to show how we worked with AI to build and run the platform in 2026, not to recommend its specific decisions. See [how to read these records](README.md#how-to-read-these-records).

> **Status:** Snapshot 2026-06. Implemented. Pod-pinned output fetches landed on both the OpenAI-compatible path and the native path. The follow-ups (a per-job filename prefix, serving OpenAI outputs from object storage, and cleaning up pod-local outputs) were designed and not built.

## Context

In April 2026 a pool went from one replica to two during an early production session. Within the hour, clients began occasionally receiving an image from an earlier request: a different prompt, and a visibly different LoRA strength. Earlier in the day, with one replica, everything had been correct.

Three things combined:

1. **Output fetch re-resolved the pool.** After a prompt finished, the handler fetched the output file through the pool's Service, which could land on a different pod from the one that ran the prompt. With two or more replicas this gave a 404 about half the time.
2. **Filenames collide across pods.** ComfyUI names outputs `<prefix>_<counter>_.png`, and each pod's counter starts at `00001`. Two workflows shared one `SaveImage` prefix. A wrong-pod fetch could therefore find a file with the right name from an older job and return it with a 200.
3. **Outputs never get cleaned up.** Pool pods keep every output on ephemeral storage until the pod dies, so stale same-named files pile up.

## Decision

- **Pin the fetch to the producing pod.** The job records the pod IP that ran it, and the OpenAI-compatible handler fetches outputs from that pod directly.
- **Expose the pin on the native API.** The prompt response includes `pod: <ip>`, and `GET /workflows/{name}/output/{filename}?pod=<ip>` fetches from that pod. The `pod` value must be a bare IP (or `ip:port`). Anything with a scheme, path or userinfo is rejected, and the dispatcher builds the URL itself, which keeps the parameter from becoming a general fetch-any-URL hole. It is not checked against the pool's pod list, so treat the dispatcher as an internal service. Without `?pod=` the old routing applies, so older clients keep working.
- **Give every workflow a unique `SaveImage` prefix** as a workflow-authoring rule.
- A regression test (`TestGetOutputPinnedPod`) asserts that the outbound request goes to exactly the pinned IP.

## Designed, not built

- **Per-job filename prefix.** Rewrite each `SaveImage` `filename_prefix` to include a short job ID before submitting, making every filename unique regardless of pod or counter.
- **Serve OpenAI outputs from object storage.** The job worker already uploads outputs to `s3://<bucket>/jobs/{id}/outputs/`. Reading from there removes the wrong-pod class of bug entirely.
- **Clean up pod outputs** after the upload, which becomes safe once outputs come from object storage.
- **The legacy, non-Jobs submit path** (`ENABLE_JOBS_API=false`) does not return `pod`, because it has no recorded pod IP. It would need the host parsed from the pool client.
- **Client correlation labels** (a session ID header on the OpenAI endpoint, or simply using the Jobs API's labels) for end-to-end tracing.

## Consequences

- Multi-replica pools are safe for output retrieval as long as clients round-trip `pod` (native API) or use the OpenAI or Jobs paths.
- The lesson is general: **with more than one replica, any follow-up request about a job must go to the replica that ran it**, or come from shared storage. A same-name file on the wrong replica turns a loud 404 into a silent wrong answer.
- Different LoRA strengths across related workflows make any routing error far more visible to users. Keep strengths consistent where workflows are meant to look alike.
