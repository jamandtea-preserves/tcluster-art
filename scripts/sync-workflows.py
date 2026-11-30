#!/usr/bin/env python3
# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""Workflow metafile generator and ConfigMap syncer.

Usage:
    python scripts/sync-workflows.py meta          # generate missing .meta.json files
    python scripts/sync-workflows.py meta --all    # regenerate ALL .meta.json files
    python scripts/sync-workflows.py configmap     # sync workflows-configmap.yaml
    python scripts/sync-workflows.py all           # do both (meta then configmap)

The meta generator reads each workflow JSON, detects node types (KSampler,
CLIPTextEncode, LoadImage, EmptyLatentImage, ControlNet, etc.), and writes
a .meta.json sidecar with the dispatcher's expected schema.

The configmap syncer reads all .json and .meta.json files from the workflows
directory and writes them into the gitops ConfigMap YAML.

TODO: The meta generator currently cannot produce "hand-crafted" metafile fields that
require human intent — e.g. `resources` (VRAM measurements), custom `description`
overrides, or prompt mappings that target a text-concat node instead of the auto-detected
CLIPTextEncode. The `--all` merge logic preserves these fields when they already exist,
but can't create them for new workflows. We should support this via one or more of:
  - CLI flags to specify extra node overrides (e.g. `--extra prompt=177:string_b`)
  - A per-workflow override file (e.g. `component.overrides.json`) that the generator
    reads and merges into the auto-detected result
  - A global config listing node class_types or _meta titles that should always be
    included as extras (e.g. "always map ControlNetApplyAdvanced fields")
This would make the script fully self-service for new workflows without needing manual
metafile edits afterward.
"""
from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

WORKFLOWS_DIR = Path(__file__).resolve().parent.parent / "dispatcher" / "workflows"


def compact_json(obj: dict) -> str:
    """Serialize JSON matching the existing metafile style: 2-space indent but
    small leaf objects like {"node": "X", "field": "Y"} kept on one line."""
    raw = json.dumps(obj, indent=2, ensure_ascii=False)
    # Collapse any object that contains only simple string/number values
    # and fits on one line (< 80 chars) back to inline form.
    def collapse(m: re.Match) -> str:
        block = m.group(0)
        # Parse inner content: only collapse if all values are scalars
        inner = block.strip().strip("{}")
        pairs = [line.strip().rstrip(",") for line in inner.split("\n") if line.strip()]
        if all(re.match(r'^"[^"]+": ("[^"]*"|\d+(\.\d+)?|true|false|null)$', p) for p in pairs):
            oneline = "{" + ", ".join(pairs) + "}"
            if len(oneline) < 80:
                return oneline
        return block
    # Match JSON objects that are 2-4 lines (opening brace, 1-2 key-value pairs, closing brace)
    result = re.sub(
        r'\{\n(?:\s+"[^"]+": (?:"[^"]*"|\d+(?:\.\d+)?|true|false|null),?\n){1,2}\s+\}',
        collapse,
        raw,
    )
    return result
CONFIGMAP_PATH = (
    Path(__file__).resolve().parent.parent
    / "gitops"
    / "production"
    / "workflows-configmap.yaml"
)


# ---------------------------------------------------------------------------
# Meta generation
# ---------------------------------------------------------------------------

def analyze_workflow(wf: dict) -> dict:
    """Analyze a ComfyUI API-format workflow and produce a meta dict."""
    meta: dict = {}
    extras: dict = {}

    # Classify nodes by class_type
    nodes_by_type: dict[str, list[tuple[str, dict]]] = {}
    for node_id, node in wf.items():
        ct = node.get("class_type", "")
        nodes_by_type.setdefault(ct, []).append((node_id, node))

    # --- Prompt / negative prompt ---
    for node_id, node in nodes_by_type.get("CLIPTextEncode", []):
        title = node.get("_meta", {}).get("title", "").lower()
        if "negative" in title:
            meta["negative_prompt"] = {"node": node_id, "field": "text"}
        elif "positive" in title or "negative" not in title:
            meta["prompt"] = {"node": node_id, "field": "text"}

    # TextEncodeQwenImageEditPlus (edit workflows)
    for node_id, node in nodes_by_type.get("TextEncodeQwenImageEditPlus", []):
        meta["prompt"] = {"node": node_id, "field": "prompt"}

    # --- Type: edit if LoadImage exists, else generation ---
    load_images = nodes_by_type.get("LoadImage", [])
    meta_type = "edit" if load_images else "generation"

    # Map images
    if load_images:
        meta["image"] = {"node": load_images[0][0], "field": "image"}
        for i, (nid, _) in enumerate(load_images[1:], start=2):
            extras[f"image{i}"] = {"node": nid, "field": "image"}

    # --- Size from EmptyLatentImage ---
    for node_id, node in nodes_by_type.get("EmptyLatentImage", []):
        meta["size"] = {
            "width": {"node": node_id, "field": "width"},
            "height": {"node": node_id, "field": "height"},
        }
        break

    # --- KSampler: seed, and possibly inline steps/cfg ---
    for node_id, node in nodes_by_type.get("KSampler", []):
        inputs = node.get("inputs", {})
        extras["seed"] = {"node": node_id, "field": "seed"}
        # If steps/cfg are inline scalars (not node references), map them
        if isinstance(inputs.get("steps"), (int, float)):
            extras["steps"] = {"node": node_id, "field": "steps"}
        if isinstance(inputs.get("cfg"), (int, float)):
            extras["cfg"] = {"node": node_id, "field": "cfg"}
        break

    # --- ControlNet extras ---
    for node_id, node in nodes_by_type.get("ControlNetApplyAdvanced", []):
        inputs = node.get("inputs", {})
        for field in ("strength", "start_percent", "end_percent"):
            if isinstance(inputs.get(field), (int, float)):
                key = f"cnet_{field}" if field != "strength" else "cnet_strength"
                extras[key] = {"node": node_id, "field": field}
        break

    # --- Preprocessor selector ---
    for node_id, node in nodes_by_type.get("ControlNetPreprocessorSelector", []):
        extras["preprocessor"] = {"node": node_id, "field": "preprocessor"}
        break

    # --- AIO preprocessor resolution ---
    for node_id, node in nodes_by_type.get("AIO_Preprocessor", []):
        inputs = node.get("inputs", {})
        if isinstance(inputs.get("resolution"), (int, float)):
            extras["aux_resolution"] = {"node": node_id, "field": "resolution"}
        break

    # --- Build description ---
    has_cnet = bool(nodes_by_type.get("ControlNetApplyAdvanced"))
    width = wf.get(meta.get("size", {}).get("width", {}).get("node", ""), {}).get(
        "inputs", {}
    ).get("width", "?")
    height = wf.get(meta.get("size", {}).get("height", {}).get("node", ""), {}).get(
        "inputs", {}
    ).get("height", "?")

    if meta_type == "edit" and has_cnet:
        desc = f"ControlNet scribble-guided image generation ({width}x{height})"
    elif meta_type == "edit":
        desc = f"Image edit workflow ({width}x{height})"
    else:
        desc = f"Text-to-image generation ({width}x{height})"

    # Default VRAM estimate based on workflow type — edit workflows with
    # conditioning images need more VRAM than pure text-to-image.
    default_vram = 47616 if meta_type == "edit" else 32256
    resources = {
        "peak_vram_mib": default_vram,
        "peak_vram_source": "estimated-default",
        "peak_vram_notes": "Auto-generated default; benchmark and update with actual measured value",
    }

    result = {"description": desc, "type": meta_type}
    # Insert known top-level fields in order
    for key in ("prompt", "negative_prompt", "image", "size"):
        if key in meta:
            result[key] = meta[key]
    result["resources"] = resources
    if extras:
        result["extra"] = extras
    return result



def merge_meta(generated: dict, existing: dict) -> dict:
    """Merge a generated metafile into an existing one, preserving hand-crafted
    fields (resources, description overrides, custom node mappings, etc.).

    Only ADDS keys that are missing from the existing metafile — never overwrites
    hand-crafted mappings (e.g. a prompt pointing at a text-concat node rather than
    the CLIPTextEncode that the auto-detector would pick)."""
    result = dict(existing)

    # Add missing top-level keys only
    for key in ("type", "prompt", "negative_prompt", "image", "size"):
        if key in generated and key not in result:
            result[key] = generated[key]

    # Merge extras: add new keys, don't overwrite existing ones
    if "extra" in generated:
        existing_extra = result.get("extra", {})
        for k, v in generated["extra"].items():
            if k not in existing_extra:
                existing_extra[k] = v
        result["extra"] = existing_extra

    return result


def cmd_meta(args: argparse.Namespace) -> int:
    """Generate .meta.json files for workflows that don't have one."""
    workflow_files = sorted(WORKFLOWS_DIR.glob("*.json"))
    workflow_files = [f for f in workflow_files if not f.name.endswith(".meta.json")]

    generated = 0
    skipped = 0
    for wf_path in workflow_files:
        meta_path = wf_path.with_suffix("").with_suffix(".meta.json")
        exists = meta_path.exists()
        if exists and not args.all:
            skipped += 1
            continue

        with open(wf_path, encoding="utf-8") as f:
            wf = json.load(f)

        meta = analyze_workflow(wf)

        # If regenerating an existing file, merge to preserve hand-crafted fields
        if exists:
            with open(meta_path, encoding="utf-8") as f:
                existing = json.load(f)
            meta = merge_meta(meta, existing)

        with open(meta_path, "w", encoding="utf-8", newline="\n") as f:
            f.write(compact_json(meta))
            f.write("\n")

        action = "regenerated" if exists else "generated"
        print(f"  {action}: {meta_path.name}")
        generated += 1

    print(f"\n  {generated} generated, {skipped} skipped (already exist)")
    if skipped and not args.all:
        print("  (use --all to regenerate existing metafiles)")
    return 0


# ---------------------------------------------------------------------------
# ConfigMap sync
# ---------------------------------------------------------------------------

def cmd_configmap(_args: argparse.Namespace) -> int:
    """Sync all workflow files into the gitops ConfigMap YAML."""
    if not CONFIGMAP_PATH.exists():
        print(f"ERROR: ConfigMap not found at {CONFIGMAP_PATH}", file=sys.stderr)
        return 1

    with open(CONFIGMAP_PATH, encoding="utf-8") as f:
        content = f.read().replace("\r\n", "\n")

    # Collect the workflow, .meta.json and .warmup.json files (skip subdirs
    # like bak/). The dispatcher reads all three kinds from the mounted
    # ConfigMap directory, so warmups must ship in it too.
    all_files = sorted(
        f for f in WORKFLOWS_DIR.glob("*.json")
        if f.parent == WORKFLOWS_DIR
    )

    updated = 0
    added = 0
    for wf_file in all_files:
        fname = wf_file.name
        with open(wf_file, encoding="utf-8") as f:
            file_content = f.read().strip().replace("\r\n", "\n")

        key = f"  {fname}: |"

        if key in content:
            # Replace existing entry
            lines = content.split("\n")
            new_lines = []
            skip = False
            for line in lines:
                if line.rstrip() == key:
                    skip = True
                    new_lines.append(key)
                    for wf_line in file_content.split("\n"):
                        new_lines.append(f"    {wf_line}")
                    continue
                if skip:
                    stripped = line.rstrip()
                    if (
                        stripped.startswith("  ")
                        and not stripped.startswith("    ")
                        and ":" in stripped
                    ):
                        skip = False
                    elif stripped and not stripped.startswith(" "):
                        skip = False
                    else:
                        continue
                if not skip:
                    new_lines.append(line)
            content = "\n".join(new_lines)
            updated += 1
        else:
            # Append new entry
            indent_content = "\n".join(
                f"    {line}" for line in file_content.split("\n")
            )
            content = content.rstrip() + f"\n  {fname}: |\n{indent_content}\n"
            added += 1
            print(f"  added: {fname}")

    # Remove ConfigMap entries whose source file no longer exists in
    # the workflows directory (e.g. moved to archive/).
    source_names = {f.name for f in all_files}
    lines = content.split("\n")
    new_lines = []
    skip = False
    removed = 0
    for line in lines:
        stripped = line.rstrip()
        # Detect a data key like "  some-file.json: |"
        if (
            re.match(r"^  \S+\.json: \|$", stripped)
            and not stripped.startswith("    ")
        ):
            key_name = stripped.split(":")[0].strip()
            if key_name not in source_names:
                skip = True
                removed += 1
                print(f"  removed: {key_name}")
                continue
        if skip:
            if (
                stripped.startswith("  ")
                and not stripped.startswith("    ")
                and ":" in stripped
            ):
                skip = False
            elif stripped and not stripped.startswith(" "):
                skip = False
            else:
                continue
        if not skip:
            new_lines.append(line)
    content = "\n".join(new_lines)

    with open(CONFIGMAP_PATH, "w", encoding="utf-8", newline="\n") as f:
        f.write(content)

    print(f"\n  {updated} updated, {added} added, {removed} removed in {CONFIGMAP_PATH.name}")
    return 0


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------

def main() -> int:
    parser = argparse.ArgumentParser(
        description="Workflow metafile generator and ConfigMap syncer"
    )
    sub = parser.add_subparsers(dest="command")

    meta_parser = sub.add_parser("meta", help="Generate .meta.json files")
    meta_parser.add_argument(
        "--all", action="store_true", help="Regenerate ALL metafiles"
    )

    sub.add_parser("configmap", help="Sync workflows to ConfigMap YAML")
    sub.add_parser("all", help="Run meta + configmap")

    args = parser.parse_args()

    if args.command == "meta":
        return cmd_meta(args)
    elif args.command == "configmap":
        return cmd_configmap(args)
    elif args.command == "all":
        args.all = False
        print("=== Generating metafiles ===")
        rc = cmd_meta(args)
        if rc != 0:
            return rc
        print("\n=== Syncing ConfigMap ===")
        return cmd_configmap(args)
    else:
        parser.print_help()
        return 1


if __name__ == "__main__":
    sys.exit(main())
