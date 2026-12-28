#!/usr/bin/env python3
"""Build source-only Git snapshots for the pinned LegoReview-Bench test split."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import fcntl
from hashlib import sha256
import json
from pathlib import Path
import re
import subprocess
import tarfile
from tempfile import TemporaryDirectory

from common import LEGO, digest, fetch_file, frozen_diff, git, load, pr_background, save, verify

REVISION = "b8cc5924d9da851e9f2975515cd452d062f3058d"
SOURCE = f"https://huggingface.co/datasets/Lego-X/LegoReview-Bench/resolve/{REVISION}/"
MANIFEST_SHA256 = "b6ee41861b2910b09ac15a8216ab76c30c62e362ef7122936224b644d8575f27"


def source_file(root, local, name, checksum):
    if local is None:
        path = root / "source" / name
        fetch_file(path, SOURCE + name, checksum)
    else:
        path = local / name
        if digest(path) != checksum:
            raise ValueError(f"Source checksum mismatch for {name}")
    return path


def published_entries(inventory):
    # Gitlinks have a commit ID but no source blob. External symlinks were
    # deliberately omitted from both trees by the upstream data publisher.
    yield from inventory["files"]
    for entry in inventory["unavailable"]:
        if entry["kind"] == "commit":
            yield entry
        elif entry["reason"] != "external_symlink_not_materialized":
            raise ValueError(f"Unexpected unavailable file {entry['path']}")


def import_snapshots(repo, case, archive, inventories):
    git(repo, "init", "--quiet", "--bare", "--template=", "--object-format=sha1")
    with subprocess.Popen(["git", "-C", str(repo), "fast-import", "--quiet", "--done"],
                          stdin=subprocess.PIPE) as process:
        write = process.stdin.write
        marks = {}
        with tarfile.open(archive, "r|gz") as bundle:
            for member in bundle:
                if not member.isfile() or not re.fullmatch(r"blobs/[0-9a-f]{64}", member.name):
                    raise ValueError(f"Unexpected blob in {case}")
                data = bundle.extractfile(member).read()
                key = sha256(data).hexdigest()
                if member.name != f"blobs/{key}" or key in marks:
                    raise ValueError(f"Invalid or repeated source blob in {case}")
                marks[key] = len(marks) + 1
                write(f"blob\nmark :{marks[key]}\ndata {len(data)}\n".encode())
                write(data)
                write(b"\n")
        for index, (role, inventory) in enumerate(inventories.items()):
            mark = len(marks) + index + 1
            message = f"{case} {role}"
            write(f"commit refs/heads/{role}\nmark :{mark}\n"
                  f"committer Benchmark <benchmark@localhost> 1730000000 +0000\n"
                  f"data {len(message)}\n{message}\n".encode())
            if index:
                write(f"from :{mark - 1}\n".encode())
            write(b"deleteall\n")
            for entry in published_entries(inventory):
                path = json.dumps(entry["path"], ensure_ascii=False)
                obj = entry["oid"] if entry["kind"] == "commit" else f":{marks[entry['sha256']]}"
                write(f"M {entry['mode']} {obj} {path}\n".encode())
            write(b"\n")
        write(b"done\n")
    if process.returncode:
        raise ValueError(f"Git import failed for {case}")

    for role, inventory in inventories.items():
        if git(repo, "rev-parse", f"{role}^{{tree}}").decode().strip() == inventory["tree_oid"]:
            continue
        expected = {e["path"]: (e["mode"], e["kind"], e["oid"]) for e in published_entries(inventory)}
        actual = {}
        for record in git(repo, "ls-tree", "-rz", role).decode().split("\0")[:-1]:
            meta, path = record.split("\t", 1)
            actual[path] = tuple(meta.split())
        if actual != expected or len(expected) == len(inventory["files"]) + len(inventory["unavailable"]):
            raise ValueError(f"Source tree mismatch for {case} {role}")
    git(repo, "symbolic-ref", "HEAD", "refs/heads/target")


def patch_body(data):
    # Git versions and working-tree attributes can change function headings.
    return re.sub(rb"^(@@ [^@\n]+ @@)[^\n]*", rb"\1", data, flags=re.MULTILINE)


def prepare_case(root, local, files, case):
    def get(name):
        return source_file(root, local, name, files[name])

    info = load(get(f"inputs/{case}/input.json"))
    if info["instance_id"] != case:
        raise ValueError(f"Input ID mismatch for {case}")
    folder = root / "inputs" / case
    if folder.exists():
        row = load(folder / "case.json")
        if row["case_id"] != case or row["patch_sha256"] != info["patch_file"]["sha256"]:
            raise ValueError(f"Stale input for {case}")
        verify(root, row, LEGO)
        return row

    inventories = {role: load(get(info[role + "_inventory"]["path"])) for role in ("baseline", "target")}
    archive = get(info["source_archive"]["path"])
    with TemporaryDirectory(dir=folder.parent) as temp:
        stage = Path(temp) / case
        repo = stage / "repo"
        repo.mkdir(parents=True)
        import_snapshots(repo, case, archive, inventories)
        base, head = git(repo, "rev-parse", "baseline", "target").decode().splitlines()
        patch = frozen_diff(repo, base, head, full_index=True)
        if not patch or patch_body(patch) != patch_body(get(info["patch_file"]["path"]).read_bytes()):
            raise ValueError(f"Published patch mismatch for {case}")
        background, truncated = pr_background(info["pr_title"], info["pr_description"])
        (stage / "background.txt").write_bytes(background)
        (stage / "diff.patch").write_bytes(patch)
        row = {
            "case_id": case, "nwo": info["repo"], "pr_number": info["pr_number"],
            "base": base, "merge_base": base, "head": head,
            "source_base": info["base_commit"], "source_head": info["review_commit"],
            "patch_sha256": info["patch_file"]["sha256"], "diff_sha256": sha256(patch).hexdigest(),
            "background_sha256": sha256(background).hexdigest(), "background_truncated": truncated,
        }
        save(stage / "case.json", row)
        stage.rename(folder)
    return row


def prepare(args):
    root = args.dataset.resolve()
    (root / "inputs").mkdir(parents=True, exist_ok=True)
    with (root / ".prepare.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        existing = root / "manifest.json"
        if existing.is_file():
            prior = load(existing)
            if not isinstance(prior, dict) or prior.get("dataset") != LEGO or prior.get("source_revision") != REVISION:
                raise ValueError("The output directory contains a different dataset or revision")
        data = load(source_file(root, args.source, "manifest.json", MANIFEST_SHA256))
        files = {item["path"]: item["sha256"] for item in data["files"]}
        ids = [name.split("/")[1] for name in files if re.fullmatch(r"inputs/BCR-\d+/input.json", name)]
        if len(ids) != 75:
            raise ValueError("Expected 75 LegoReview-Bench test cases")
        with ThreadPoolExecutor(max_workers=args.jobs) as pool:
            rows = list(pool.map(lambda case: prepare_case(root, args.source, files, case), ids[:args.count]))
        save(root / "manifest.json", {"dataset": LEGO, "source_revision": REVISION, "split": "test", "cases": rows})
        print(f"Prepared {len(rows)} {LEGO} snapshots")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("dataset", type=Path)
    parser.add_argument("--source", type=Path, help="read an existing pinned dataset checkout offline")
    parser.add_argument("--jobs", type=int, default=4)
    parser.add_argument("--count", type=int, choices=range(1, 76), metavar="N", default=75)
    args = parser.parse_args()
    if args.jobs < 1:
        parser.error("--jobs must be positive")
    try:
        prepare(args)
    except (OSError, ValueError, KeyError, subprocess.SubprocessError, tarfile.TarError) as error:
        parser.exit(1, f"{error}\n")


if __name__ == "__main__":
    main()
