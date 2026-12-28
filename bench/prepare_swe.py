#!/usr/bin/env python3
"""Prepare read-only Git snapshots for the pinned SWE-Review-Bench release."""

import argparse
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
import fcntl
from hashlib import sha256
from itertools import batched
import os
from pathlib import Path
import re
from shutil import copyfileobj
import subprocess
from tempfile import NamedTemporaryFile, TemporaryDirectory
from time import sleep
from urllib.request import urlopen

from common import SWE, digest, save

REVISION = "4b3fdf8ba06bdf3f98947b5ae522b40d69b6b030"
SPLITS = {
    "glm5_500": (500, "381270ef9d097d3b86f4d6f72eb634ee2f331c8ed8cbd0dbc1f3b2c7923ab08b"),
    "qwen3_coder_30b_500": (462, "972ed2bbc7a471be1af320160fdcd4093b00e4d794f9f893c9607bb048712f1b"),
    "qwen3_30b_instruct2507_500": (422, "1aa89b47948e8b984ec261aff20dc46b83475d324e0e3c8fe5bd5fcecfc8339f"),
}
FIELDS = ["instance_id", "repo", "base_commit", "problem_statement", "model_patch", "resolved", "split"]
GIT_ENV = {
    "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1", "LC_ALL": "C", "GIT_TERMINAL_PROMPT": "0",
    "GIT_NO_REPLACE_OBJECTS": "1", "GIT_NO_LAZY_FETCH": "1",
    "GIT_AUTHOR_NAME": "SWE-Review-Bench", "GIT_AUTHOR_EMAIL": "snapshot@example.invalid",
    "GIT_COMMITTER_NAME": "SWE-Review-Bench", "GIT_COMMITTER_EMAIL": "snapshot@example.invalid",
    "GIT_AUTHOR_DATE": "2026-07-01T00:00:00Z", "GIT_COMMITTER_DATE": "2026-07-01T00:00:00Z",
}


def source_rows(root, splits):
    from pyarrow.parquet import read_table

    raw = root / "parquet"
    raw.mkdir(exist_ok=True)
    rows, sources = [], []
    for split in splits:
        expected, checksum = SPLITS[split]
        name = f"{split}-00000-of-00001.parquet"
        path = raw / name
        if not path.exists():
            url = f"https://huggingface.co/datasets/{SWE}/resolve/{REVISION}/data/{name}"
            with NamedTemporaryFile(dir=raw, delete=False) as out:
                part = Path(out.name)
                try:
                    with urlopen(url, timeout=90) as response:
                        copyfileobj(response, out)
                    out.close()
                    if digest(part) != checksum:
                        raise ValueError(f"Checksum mismatch for downloaded {name}")
                    part.replace(path)
                finally:
                    part.unlink(missing_ok=True)
        if digest(path) != checksum:
            raise ValueError(f"Checksum mismatch for {path}")
        table = read_table(path, columns=FIELDS)
        if table.num_rows != expected:
            raise ValueError(f"{split} has {table.num_rows} rows, expected {expected}")
        for row in table.to_pylist():
            if not re.fullmatch(r"[A-Za-z0-9_.-]+", row["instance_id"]) or row["split"] != split:
                raise ValueError(f"Invalid instance in {split}")
            if not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", row["repo"]) or any(
                part in (".", "..") for part in row["repo"].split("/")
            ):
                raise ValueError(f"Invalid repository in {split}")
            if not re.fullmatch(r"[a-f0-9]{40}", row["base_commit"]) or type(row["resolved"]) is not bool:
                raise ValueError(f"Invalid base or decision in {split}")
            rows.append(row | {"id": f"{split}--{row['instance_id']}"})
        sources.append({"file": str(path.relative_to(root)), "bytes": path.stat().st_size, "sha256": checksum})
    if len({row["id"] for row in rows}) != len(rows):
        raise ValueError("Duplicate SWE-Review-Bench case ID")
    save(root / "source.json", {"dataset": SWE, "revision": REVISION, "files": sources})
    return rows


def git(repo, *args, data=None, index=None, network=False):
    env = {**os.environ, **GIT_ENV}
    if index is not None:
        env["GIT_INDEX_FILE"] = str(index)
    cmd = ["git", "-C", str(repo), "-c", "core.hooksPath=/dev/null", "-c", "core.autocrlf=false",
           "-c", "protocol.allow=never"]
    if network:
        cmd.extend(("-c", "protocol.https.allow=always", "-c", "http.version=HTTP/1.1"))
    return subprocess.run([*cmd, *args], input=data, env=env, capture_output=True,
                          timeout=300 if network else 90, check=True).stdout


def fetch_bases(repo, name, bases):
    have = git(repo, "for-each-ref", "--format=%(objectname)", "refs/bench/base").decode().splitlines()
    missing = sorted(set(bases) - set(have))
    for chunk in batched(missing, 32):
        specs = [f"{base}:refs/bench/base/{base}" for base in chunk]
        for attempt in range(3):
            try:
                git(repo, "fetch", "--quiet", "--no-tags", "--depth=1", "--no-write-fetch-head",
                    f"https://github.com/{name}.git", *specs, network=True)
                break
            except subprocess.SubprocessError:
                if attempt == 2:
                    raise
                sleep(2 ** attempt)


def background(issue):
    text = issue.strip()
    encoded = text.encode("utf-8")
    notice = b"\n\n[Issue text truncated to fit the review context input.]"
    if len(encoded) <= 16384:
        return encoded, False
    return encoded[:16384-len(notice)].decode("utf-8", errors="ignore").encode("utf-8") + notice, True


def prepare_case(root, repo, row):
    base = row["base_commit"]
    patch = row["model_patch"].encode("utf-8")
    with TemporaryDirectory(prefix="swe-index-") as tmp:
        index = Path(tmp) / "index"
        git(repo, "read-tree", base, index=index)
        recount = False
        try:
            git(repo, "apply", "--cached", "--whitespace=nowarn", "-", data=patch, index=index)
        except subprocess.CalledProcessError:
            # Generated hunks can have incorrect header counts. Recompute
            # those counts while preserving the candidate's source lines.
            git(repo, "read-tree", base, index=index)
            git(repo, "apply", "--cached", "--recount", "--whitespace=nowarn", "-", data=patch, index=index)
            recount = True
        tree = git(repo, "write-tree", index=index).decode().strip()
    head = git(repo, "commit-tree", tree, "-p", base, "-m", "Apply frozen SWE-Review-Bench candidate").decode().strip()
    rendered = git(repo, "diff", "--no-ext-diff", "--no-textconv", "--find-renames", "--binary", base, head)
    if not rendered:
        raise ValueError("Empty candidate diff")
    git(repo, "update-ref", f"refs/bench/candidates/{row['id']}", head)
    folder = root / "inputs" / row["id"]
    folder.mkdir(parents=True, exist_ok=True)
    link = folder / "repo"
    if not link.is_symlink() and not link.exists():
        link.symlink_to(os.path.relpath(repo, folder), target_is_directory=True)
    if link.resolve() != repo.resolve():
        raise ValueError(f"Existing snapshot refers to a different repository at {link}")
    text, truncated = background(row["problem_statement"])
    for filename, content in (("candidate.patch", patch), ("diff.patch", rendered), ("background.txt", text)):
        (folder / filename).write_bytes(content)
    return {key: row[key] for key in ("id", "instance_id", "repo", "split")} | {
        "base": base, "head": head, "merge_base": base, "patch_sha256": sha256(patch).hexdigest(),
        "diff_sha256": sha256(rendered).hexdigest(), "background_sha256": sha256(text).hexdigest(),
        "background_truncated": truncated, "recounted_hunks": recount,
    }


def failure(error):
    stderr = getattr(error, "stderr", None)
    return stderr.decode(errors="replace").strip()[-800:] if stderr else str(error)


def prepare_repo(root, name, rows):
    repo = root / "git" / f"{name}.git"
    repo.mkdir(parents=True, exist_ok=True)
    try:
        git(repo, "init", "--bare", "-q")
        fetch_bases(repo, name, (row["base_commit"] for row in rows))
    except (OSError, subprocess.SubprocessError) as error:
        reason = failure(error)
        print(f"{name}: could not fetch base commits: {reason}", flush=True)
        return [], {row["id"]: reason for row in rows}

    prepared, errors = [], {}
    for row in rows:
        try:
            prepared.append(prepare_case(root, repo, row))
        except (OSError, subprocess.SubprocessError, ValueError) as error:
            errors[row["id"]] = failure(error)
    print(f"{name}: prepared {len(prepared)}/{len(rows)} snapshots", flush=True)
    return prepared, errors


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("--split", action="append", choices=SPLITS)
    parser.add_argument("--jobs", type=int, default=4, help="parallel repository preparations")
    args = parser.parse_args()
    if args.jobs < 1:
        parser.error("--jobs must be positive")
    root = args.directory.resolve()
    root.mkdir(parents=True, exist_ok=True)
    try:
        with (root / ".prepare.lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            rows = source_rows(root, list(dict.fromkeys(args.split or SPLITS)))
            repos = defaultdict(list)
            for row in rows:
                repos[row["repo"]].append(row)
            (root / "labels").mkdir(exist_ok=True)
            save(root / "labels" / "decision.json", {
                row["id"]: "approve" if row["resolved"] else "request_changes" for row in rows
            })
            errors, prepared = {}, {}
            with ThreadPoolExecutor(max_workers=args.jobs) as pool:
                for cases, problems in pool.map(lambda pair: prepare_repo(root, *pair), repos.items()):
                    prepared.update((case["id"], case) for case in cases)
                    errors.update(problems)
            ordered = [prepared[row["id"]] for row in rows if row["id"] in prepared]
            save(root / "manifest.json", {"dataset": SWE, "revision": REVISION, "cases": ordered})
            save(root / "summary.json", {
                "dataset": SWE, "revision": REVISION, "requested": len(rows), "prepared": len(ordered),
                "splits": Counter(case["split"] for case in ordered),
                "truncated_issue_contexts": sum(case["background_truncated"] for case in ordered),
                "recounted_candidate_hunks": sum(case["recounted_hunks"] for case in ordered),
                "preparation_errors": errors,
            })
            print(f"Prepared {len(ordered)}/{len(rows)} snapshots in {root}", flush=True)
            if errors:
                parser.exit(1, f"See {root / 'summary.json'} for failed cases.\n")
    except (ImportError, ValueError, OSError) as error:
        parser.exit(1, f"{error}\n")


if __name__ == "__main__":
    main()
