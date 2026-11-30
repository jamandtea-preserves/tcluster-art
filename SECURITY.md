# Security

tcluster-art is an archived reference snapshot. It receives no maintenance and no security
updates, and the platform it describes no longer runs. The versions pinned here will age. Read
[docs/snapshot.md](docs/snapshot.md) before building any part of it.

Neither the platform service nor the dispatcher has authentication of its own. We ran them only
inside a private network or behind access controls at the cluster and cloud layer.
[docs/deploying.md](docs/deploying.md#before-you-start-access) says what anyone who can reach them
can do, and what we hardened for publication.

## Reporting

If you find a credential, an internal identifier or other sensitive material that should not have
been published in this repository, email J Aaron Farr at <farra@apache.org>. Please do not open a
public issue for it.

Vulnerabilities in the upstream projects this repository uses (ComfyUI and its custom nodes,
Argo Workflows, KAI Scheduler and the rest) belong with those projects.
