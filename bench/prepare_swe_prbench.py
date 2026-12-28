#!/usr/bin/env python3
"""Prepare pinned Git snapshots for SWE-PRBench."""

import argparse
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor
import fcntl
from hashlib import sha256
import json
import os
from pathlib import Path
import re
import subprocess
from tempfile import TemporaryDirectory
from time import sleep

from common import SWE_PR, digest, fetch_file, frozen_diff, git, load, pr_background, save, verify

SWE_DATA = "foundry-ai/swe-prbench"
SWE_REVISION = "b87f5797aef3ed2c3153bb1304ea4d801d36ba6e"
SOURCE = {
    "full": ("prs.jsonl", "a58e1f713533f6bc260a93f6e234b85acd16a77f55a756893694b96495eb43cd", 350),
    "paper": ("evals/eval_100.json", "0f08bc5719763749ead7b71270ed79ab4955aad3e5c94b25827a5ebb7256ac25", 100),
}
SLUG = re.compile(r"[A-Za-z0-9_.-]+")
SHA = re.compile(r"[0-9a-f]{40}")
FILE_DIFF = re.compile(rb"(?m)(?=^diff --git )")
DIFF_INDEX = re.compile(rb"^index ([0-9a-f]+)\.\.([0-9a-f]+)", re.MULTILINE)


def swe_url(name):
    return f"https://huggingface.co/datasets/{SWE_DATA}/resolve/{SWE_REVISION}/dataset/{name}"


def source_file(root, split):
    name, checksum, expected = SOURCE[split]
    path = root / "source" / Path(name).name
    fetch_file(path, swe_url(name), checksum)
    if path.suffix == ".jsonl":
        rows = [json.loads(line) for line in path.read_bytes().splitlines() if line.strip()]
    else:
        rows = load(path)
    if not isinstance(rows, list) or len(rows) != expected:
        raise ValueError(f"Expected {expected} cases in {path.name}")
    return rows


def benchmark_rows(root, split):
    full = {row["task_id"]: row for row in source_file(root, "full")}
    if len(full) != SOURCE["full"][2]:
        raise ValueError("Duplicate SWE-PRBench task IDs")
    selected = [full[row["task_id"]] for row in source_file(root, split)] if split != "full" else full.values()
    rows = [{
        "case_id": row["task_id"], "nwo": row["repo"], "pr_number": row["pr_number"],
        "base": row["base_commit"], "head": row["head_commit"], "title": row["title"],
        "body": row.get("description") or "", "language": row["language"], "difficulty": row["difficulty"],
        "pr_type": row.get("pr_type") or "", "source_patch": row["diff_patch"],
    } for row in selected]
    ids = set()
    for row in rows:
        key = row["case_id"]
        parts = row["nwo"].split("/")
        if not SLUG.fullmatch(key) or key in {".", ".."} or key in ids:
            raise ValueError(f"Invalid or duplicate case ID {key!r}")
        if len(parts) != 2 or any(part in {".", ".."} or not SLUG.fullmatch(part) for part in parts):
            raise ValueError(f"Invalid repository in {key}")
        if not all(SHA.fullmatch(row[field]) for field in ("base", "head")) or row["pr_number"] < 1:
            raise ValueError(f"Invalid PR number or commit SHA in {key}")
        ids.add(key)
    return rows


def materialize_commits(pool, row):
    base, head = row["base"], row["head"]
    merge = subprocess.run(
        ["git", "-C", str(pool), "merge-base", base, head], capture_output=True, timeout=30,
    )
    if merge.returncode == 0:
        git(pool, "update-ref", f"refs/bench/{row['case_id']}/base", base)
        git(pool, "update-ref", f"refs/bench/{row['case_id']}/head", head)
        return merge.stdout.decode().strip()
    key = row["case_id"]
    upstream = row["nwo"]
    refs = (f"{base}:refs/bench/{key}/base", f"{head}:refs/bench/{key}/head")
    for depth in (8, 32, 128, 512):
        for attempt in range(3):
            try:
                git(pool, "-c", "protocol.allow=never", "-c", "protocol.https.allow=always",
                    "-c", "http.version=HTTP/1.1", "fetch", "--quiet", "--no-tags", "--no-auto-maintenance",
                    "--no-write-fetch-head", f"--depth={depth}", f"https://github.com/{upstream}.git", *refs)
                break
            except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
                if attempt == 2:
                    raise
                sleep(2 ** attempt)
        try:
            return git(pool, "merge-base", base, head).decode().strip()
        except subprocess.CalledProcessError as error:
            if error.returncode != 1:
                raise
    raise ValueError(f"Could not establish a common ancestor for {key}")


def restore_binary_diffs(source, frozen):
    """Replace GitHub's payload-free binary sections with the pinned objects' diff."""
    full = {part.partition(b"\n")[0]: part for part in FILE_DIFF.split(frozen) if b"\nGIT binary patch\n" in part}
    verified = []
    for part in FILE_DIFF.split(source):
        if b"\nBinary files " in part:
            header = part.partition(b"\n")[0]
            replacement = full.get(header)
            published_index = DIFF_INDEX.search(part)
            frozen_index = DIFF_INDEX.search(replacement or b"")
            if not published_index or not frozen_index or any(
                not exact.startswith(short) for exact, short in zip(frozen_index.groups(), published_index.groups())
            ):
                raise ValueError(f"Published binary blob IDs differ from the pinned tree for {header!r}")
            part = replacement
        verified.append(part)
    return b"".join(verified)


def validate_source_patch(repo, index, row, frozen_patch):
    env = {**os.environ, "GIT_INDEX_FILE": str(index), "GIT_NO_REPLACE_OBJECTS": "1",
           "GIT_NO_LAZY_FETCH": "1", "LC_ALL": "C"}
    command = ["git", "-C", str(repo), "-c", "core.autocrlf=false"]
    source = row["source_patch"].encode("utf-8")
    if b"\nBinary files " in source:
        source = restore_binary_diffs(source, frozen_patch)
    subprocess.run([*command, "read-tree", row["merge_base"]], env=env, capture_output=True, timeout=90, check=True)
    subprocess.run([*command, "apply", "--cached", "--whitespace=nowarn", "-"], env=env,
                   input=source, capture_output=True, timeout=90, check=True)
    expected = git(repo, "rev-parse", f"{row['head']}^{{tree}}")
    tree = subprocess.run([*command, "write-tree"], env=env, capture_output=True, timeout=90, check=True).stdout
    if tree != expected:
        raise ValueError("The published SWE-PRBench patch does not produce the tree at the published head")


def prepare_case(root, pool, row):
    key = row["case_id"]
    folder = root / "inputs" / key
    if folder.is_dir():
        frozen = load(folder / "case.json")
        if any(frozen[k] != row[k] for k in ("nwo", "pr_number", "base", "head")):
            raise ValueError(f"Existing frozen input differs for {key}")
        verify(root, frozen, SWE_PR)
        return frozen

    merge = materialize_commits(pool, row)
    with TemporaryDirectory(prefix=f".{key}-", dir=folder.parent) as work:
        stage = Path(work) / "input"
        stage.mkdir()
        repo = stage / "repo"
        repo.mkdir()
        git(repo, "init", "--bare", "--quiet")
        # Keep each case's shallow boundary immutable while later PRs add objects to the same store.
        alternate = repo / "objects/info/alternates"
        alternate.write_text(f"{pool / 'objects'}\n", encoding="utf-8")
        if (pool / "shallow").is_file():
            (repo / "shallow").write_bytes((pool / "shallow").read_bytes())
        git(repo, "update-ref", "--no-deref", "HEAD", row["head"])
        git(repo, "update-ref", "refs/bench/base", row["base"])

        patch = frozen_diff(repo, merge, row["head"], full_index=True)
        if not patch:
            raise ValueError(f"Empty review diff for {key}")
        validate_source_patch(repo, Path(work) / "index", row | {"merge_base": merge}, patch)
        background, truncated = pr_background(row["title"], row["body"])
        (stage / "diff.patch").write_bytes(patch)
        (stage / "background.txt").write_bytes(background)
        frozen = {k: v for k, v in row.items() if k not in {"title", "body", "source_patch"}}
        frozen.update(merge_base=merge, diff_sha256=sha256(patch).hexdigest(),
                      background_sha256=sha256(background).hexdigest(), background_truncated=truncated)
        save(stage / "case.json", frozen)
        objects = os.path.relpath(pool / "objects", folder / "repo" / "objects")
        alternate.write_text(f"{objects}\n", encoding="utf-8")
        stage.rename(folder)
    return frozen


def prepare_repo(root, rows):
    pool = root / "git" / f"{rows[0]['nwo']}.git"
    pool.mkdir(parents=True, exist_ok=True)
    git(pool, "init", "--bare", "--quiet")
    results, failures = {}, {}
    for row in rows:
        key = row["case_id"]
        try:
            results[key] = prepare_case(root, pool, row)
            print(f"{key} verified", flush=True)
        except (OSError, KeyError, ValueError, subprocess.SubprocessError) as error:
            stderr = getattr(error, "stderr", None)
            failures[key] = stderr.decode(errors="replace").strip()[-1200:] if stderr else str(error)
            print(f"{key} failed: {failures[key]}", flush=True)
    return results, failures


def prepare(args, root):
    rows = benchmark_rows(root, args.split)
    if args.case:
        by_id = {row["case_id"]: row for row in rows}
        unknown = set(args.case) - by_id.keys()
        if unknown:
            raise ValueError(f"Unknown case IDs in {args.split}: {', '.join(sorted(unknown))}")
        rows = [by_id[key] for key in dict.fromkeys(args.case)]
    if args.count is not None:
        if args.count > len(rows):
            raise ValueError("The split does not contain the requested number of cases")
        rows = rows[:args.count]
    root.joinpath("inputs").mkdir(exist_ok=True)
    buckets = defaultdict(list)
    for row in rows:
        buckets[row["nwo"]].append(row)
    prepared, errors = {}, {}
    with ThreadPoolExecutor(max_workers=args.jobs) as pool:
        for done, failed in pool.map(lambda bucket: prepare_repo(root, bucket), buckets.values()):
            prepared.update(done)
            errors.update(failed)
    metadata = {"dataset": SWE_PR, "split": args.split, "source_revision": SWE_REVISION}
    save(root / "summary.json", metadata | {"requested": len(rows), "prepared": len(prepared), "errors": errors})
    if errors:
        raise ValueError(f"Prepared {len(prepared)}/{len(rows)} cases. See {root / 'summary.json'}")
    save(root / "manifest.json", metadata | {"cases": [prepared[row["case_id"]] for row in rows]})
    print(f"Prepared {len(prepared)} SWE-PRBench snapshots in {root}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("--split", choices=("paper", "full"), default="paper")
    selection = parser.add_mutually_exclusive_group()
    selection.add_argument("--case", action="append", help="prepare a case ID from the chosen split, repeatable")
    selection.add_argument("--count", type=int, help="prepare the first N cases from the chosen split")
    parser.add_argument("--jobs", type=int, default=4, help="concurrent repository preparations")
    args = parser.parse_args()
    if args.jobs < 1 or (args.count is not None and args.count < 1):
        parser.error("--jobs and --count must be positive")
    root = args.directory.resolve()
    try:
        root.mkdir(parents=True, exist_ok=True)
        with (root / ".prepare.lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            if (root / "manifest.json").is_file():
                existing = load(root / "manifest.json")
                if not isinstance(existing, dict) or existing.get("dataset") != SWE_PR:
                    raise ValueError("The output directory contains a different benchmark")
            if (root / "summary.json").is_file() and load(root / "summary.json").get("dataset") != SWE_PR:
                raise ValueError("The output directory contains a different benchmark")
            prepare(args, root)
    except (OSError, KeyError, ValueError, subprocess.SubprocessError) as error:
        parser.exit(1, f"{error}\n")


if __name__ == "__main__":
    main()
