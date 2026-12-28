"""Record source coordinates for optional review tracing."""

import re

HUNK_START = re.compile(r"^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@")


NUMBERED = re.compile(r"^[ +]\d+: (.*)$")


EXCERPT = re.compile(r"^(\d+): (.*)$")


def patch_positions(path, previous_path, patch, numbered_context):
    """Track the original and current sides of a single supplied hunk."""
    lines = patch.splitlines()
    match = HUNK_START.match(lines[0]) if lines else None
    if not match:
        return set()
    old, head = map(int, match.groups())
    positions = set()
    for line in lines[1:]:
        if line.startswith("-"):
            source = line[1:]
            if (
                old > 0
                and source.strip()
                and not source.startswith("Subproject commit ")
            ):
                positions.add(f"merge_base:{previous_path}:{old}")
            old += 1
        elif line.startswith((" ", "+")):
            numbered = (
                NUMBERED.fullmatch(line)
                if numbered_context or line.startswith("+")
                else None
            )
            source = numbered[1] if numbered else line[1:]
            if (
                head > 0
                and source.strip()
                and not source.startswith("Subproject commit ")
            ):
                positions.add(f"head:{path}:{head}")
            head += 1
            old += line.startswith(" ")
    return positions


def supplemental_trace(stage, blocks, previous_paths):
    positions = set()
    assigned = set()
    for block in blocks:
        path = block["path"]
        assigned.add(path)
        positions.update(
            patch_positions(
                path,
                previous_paths.get(path, path),
                block["diff"],
                numbered_context=stage == "context",
            )
        )
        for related in block.get("related_code", ()):
            for reference in related["references"]:
                excerpt = reference["excerpt"]
                lines = excerpt.splitlines()
                # Retrieval caps the snippet at 850 characters. The final
                # line of a capped snippet may be incomplete.
                for line in lines[:-1] if len(excerpt) == 850 else lines:
                    match = EXCERPT.fullmatch(line)
                    if match and match[2].strip():
                        positions.add(f"head:{reference['path']}:{match[1]}")
    return {
        "stage": stage,
        "assigned_files": sorted(assigned),
        "lines": sorted(positions),
    }
