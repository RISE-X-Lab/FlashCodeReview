"""Share overlapping source windows in a factual-review request."""

import json
from collections import defaultdict

GUIDE = """
For a finding with nearby_range, read that range from shared_source in the same file block.
Each shared_source item has its side, first line, and source text. nearby_range is
[shared_source index (zero-based), first line (one-based), number of lines].
"""


def compact_block(block):
    windows = defaultdict(list)
    for i, item in enumerate(block["findings"]):
        source = item["nearby_source"]
        line = item["line"]
        if source and type(line) is int and line > 0:
            windows[item["side"]].append((max(1, line - 8), i, source.split("\n")))
    shared, ranges = [], {}
    for side, items in windows.items():
        items.sort()
        segments = []
        for start, index, lines in items:
            if segments:
                first, current, refs = segments[-1]
                length = min(len(lines), first + len(current) - start)
                if (
                    length > 0
                    and current[start - first : start - first + length]
                    == lines[:length]
                ):
                    current.extend(lines[length:])
                    refs.append((index, start, len(lines)))
                    continue
            segments.append((start, list(lines), [(index, start, len(lines))]))
        for first, lines, refs in segments:
            if len(refs) < 2:
                continue
            for index, start, length in refs:
                ranges[index] = [len(shared), start, length]
            shared.append({"side": side, "start": first, "text": "\n".join(lines)})
    if not ranges:
        return block
    findings = []
    for i, item in enumerate(block["findings"]):
        if i in ranges:
            item = {k: v for k, v in item.items() if k != "nearby_source"}
            item["nearby_range"] = ranges[i]
        findings.append(item)
    return {**block, "findings": findings, "shared_source": shared}


def compact_input(prompt, pack):
    compact = [compact_block(block) for block in pack]
    size = lambda value: len(json.dumps(value, ensure_ascii=False))
    if size(pack) - size(compact) < len(GUIDE) + 120:
        return prompt, pack
    return prompt + GUIDE, compact
