# justfile
# Developer commands for tcluster-art

# Show available commands
default:
    @just --list

# --- Nix dev environment ---

# Enter dev shell (if not using direnv)
shell:
    nix develop

# Update nixpkgs pin (may change tool patch versions)
update:
    nix flake update

# Check what would be built
check:
    nix flake check

# --- Configuration ---

# Image registry to push to (override with REGISTRY=...). Must match the
# newName values in the overlay's images: block.
registry := env_var_or_default("REGISTRY", "ghcr.io/your-org")
overlay := "gitops/overlays/example"
git_sha := `git rev-parse --short HEAD`
argo_ns := "argo-workflows"

# --- Local container builds ---
#
# Usage:
#   just build trainer
#   just build comfyui --no-cache
#   just push trainer
#   just push all

# Build a container image locally
#   image: comfyui | platform-service | dispatcher | trainer | downloader
build image *args:
    #!/usr/bin/env bash
    set -euo pipefail
    image="{{image}}"
    case "$image" in
      comfyui)
        podman build {{args}} -t comfyui-platform:latest \
          -f containers/comfyui/Containerfile containers/comfyui/ ;;
      platform-service)
        podman build {{args}} --build-arg COMMIT_SHA={{git_sha}} \
          -t comfyui-platform-service:latest \
          -f platform-service/Containerfile platform-service/ ;;
      dispatcher)
        podman build {{args}} -t comfyui-dispatcher:latest \
          -f dispatcher/Containerfile dispatcher/ ;;
      trainer)
        podman build {{args}} -t comfyui-lora-trainer:latest \
          -f containers/trainer/Containerfile containers/trainer/ ;;
      downloader)
        podman build {{args}} -t comfyui-model-downloader:latest \
          -f containers/downloader/Containerfile containers/downloader/ ;;
      *)
        echo "Unknown image: $image"
        echo "Options: comfyui, platform-service, dispatcher, trainer, downloader"
        exit 1 ;;
    esac

# Optional: log podman in to Amazon ECR when REGISTRY is an ECR registry
ecr-login region="us-east-1":
    aws ecr get-login-password --region {{region}} | podman login --username AWS --password-stdin {{registry}}

# Build, push to REGISTRY (log in first), and set the new tag in the overlay
#   image: comfyui | platform-service | dispatcher | trainer | downloader | all
push image *args:
    #!/usr/bin/env bash
    set -euo pipefail
    image="{{image}}"
    tag="sha-{{git_sha}}"
    registry="{{registry}}"
    overlay="{{overlay}}"

    push_one() {
      local local_tag="$1"
      echo "==> Pushing ${local_tag}:${tag}"
      podman tag "${local_tag}:latest" "${registry}/${local_tag}:${tag}"
      podman push "${registry}/${local_tag}:${tag}"
      if [ "$local_tag" = "comfyui-platform" ]; then
        # Passed to pods as an env var, so it lives in values.yaml.
        sed -i "s|^\(  comfyui-image: \).*|\1${registry}/${local_tag}:${tag}|" "${overlay}/values.yaml"
      else
        # newTag is the line after the matching newName in the images: block.
        sed -i "\|newName: ${registry}/${local_tag}\$|{n;s|newTag: .*|newTag: ${tag}|}" "${overlay}/kustomization.yaml"
      fi
      echo "    Updated ${overlay}"
    }

    do_push() {
      local name="$1"
      just build "$name" {{args}}
      case "$name" in
        comfyui)          push_one comfyui-platform ;;
        platform-service) push_one comfyui-platform-service ;;
        dispatcher)       push_one comfyui-dispatcher ;;
        trainer)          push_one comfyui-lora-trainer ;;
        downloader)       push_one comfyui-model-downloader ;;
        *)
          echo "Unknown image: $name"
          exit 1 ;;
      esac
    }

    if [ "$image" = "all" ]; then
      for name in comfyui platform-service dispatcher trainer downloader; do
        do_push "$name"
      done
    else
      do_push "$image"
    fi
    echo "==> Done. Tag: ${tag}"

# --- Remote CI builds (optional: Argo Workflows + BuildKit) ---
#
# Requires examples/ci-argo/ applied to the cluster (see its header).
#
# Usage:
#   just ci-build trainer                  # build trainer on current branch
#   just ci-build all main                 # build all on main
#   just ci-build trainer my-feature       # build trainer on a specific branch
#   just ci-status                         # list recent CI builds
#   just ci-logs <workflow-name>           # stream logs for a build

# Submit a CI build to the cluster
#   image: comfyui | platform-service | dispatcher | trainer | downloader | all
#   ref: git branch/tag to build (default: current branch)
ci-build image="all" ref=`git branch --show-current`:
    #!/usr/bin/env bash
    set -euo pipefail
    image="{{image}}"
    ref="{{ref}}"
    ns="{{argo_ns}}"

    echo "Submitting CI build: image=${image} ref=${ref}"

    # Create a Workflow from the WorkflowTemplate via kubectl
    workflow_name="comfyui-build-$(date +%s)"
    kubectl create -n "$ns" -f - <<WORKFLOW
    apiVersion: argoproj.io/v1alpha1
    kind: Workflow
    metadata:
      generateName: comfyui-build-
      labels:
        app.kubernetes.io/name: comfyui
        app.kubernetes.io/component: ci
        comfyui.jamandtea.net/build-image: "${image}"
    spec:
      workflowTemplateRef:
        name: comfyui-build
      arguments:
        parameters:
        - name: git-ref
          value: "${ref}"
        - name: images
          value: "${image}"
    WORKFLOW

    echo ""
    echo "Watch progress:"
    echo "  just ci-status"
    echo "  kubectl -n ${ns} get workflows -l app.kubernetes.io/component=ci --sort-by=.metadata.creationTimestamp"

# List recent CI build workflows
ci-status:
    kubectl -n {{argo_ns}} get workflows \
      -l app.kubernetes.io/component=ci \
      --sort-by=.metadata.creationTimestamp \
      -o custom-columns='NAME:.metadata.name,STATUS:.status.phase,IMAGE:.metadata.labels.comfyui\.jamandtea\.net/build-image,STARTED:.status.startedAt,FINISHED:.status.finishedAt' \
      | tail -10

# Stream logs for a CI build workflow
ci-logs workflow:
    kubectl -n {{argo_ns}} logs -l workflows.argoproj.io/workflow={{workflow}} --all-containers -f --tail=50

# --- Workflow management ---

# Sync workflow JSON + meta files into the gitops ConfigMap
sync-workflows:
    python scripts/sync-workflows.py configmap

# Generate missing .meta.json files for new workflows
sync-meta:
    python scripts/sync-workflows.py meta

# Generate meta files + sync ConfigMap (full pipeline)
sync-all:
    python scripts/sync-workflows.py all

# --- Utilities ---

# Validate that the example and minimal overlays render
validate:
    kustomize build {{overlay}} > /dev/null
    kustomize build gitops/overlays/minimal > /dev/null

# Show ComfyUI resources status
status:
    kubectl get deployments,services,pvcs -n comfyui

# Show logs for a workspace instance
logs workspace:
    kubectl logs -n comfyui -l comfyui.jamandtea.net/workspace={{workspace}} --tail=100 -f
