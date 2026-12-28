#!/usr/bin/env python3
"""Index or materialize a pinned AACR-Bench v2 dataset for ReviewPR."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor, as_completed
from hashlib import sha256
import json
import os
from pathlib import Path, PurePosixPath
import re
from shutil import copy2, copytree
import signal
import subprocess
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit


AACR_COMMIT = "c99d126f17ada739d2b4d51d814b6c62a2aa4ab9"
SOURCE = "aacr-bench-v2"
LABEL_FILE = "dataset/v2/positive_samples.json"
SOURCE_SHA256 = "2e83975aba1ca06544ccecdee8d99ab7152bc1d02a3d86bce3022d8d4e3010ba"
CONTEXT = {"Diff Level": "diff-only", "File Level": "same-file", "Repo Level": "broader-project-context"}
PR_PATH = re.compile(r"/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/pull/([1-9][0-9]*)/?")


DOC_SUFFIXES = {".md", ".mdx", ".rst", ".adoc", ".asciidoc"}
GIT_ENV = {
    **os.environ,
    "GIT_CONFIG_NOSYSTEM": "1",
    "GIT_CONFIG_GLOBAL": os.devnull,
    "GIT_LFS_SKIP_SMUDGE": "1",
    "GIT_TERMINAL_PROMPT": "0",
}


def git(repo, *args, direct=False, timeout=180):
    environment = GIT_ENV
    if direct:
        environment = {**GIT_ENV, "GIT_CONFIG_VALUE_0": ""}
    command = ["git", "-C", str(repo), "-c", f"core.hooksPath={os.devnull}",
               "-c", "http.lowSpeedLimit=512", "-c", "http.lowSpeedTime=12", *args]
    with subprocess.Popen(command, env=environment, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                          start_new_session=True) as process:
        try:
            stdout, stderr = process.communicate(timeout=timeout)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            process.communicate()
            raise
    if process.returncode:
        details = stderr.decode(errors="replace").strip()
        raise RuntimeError(details or f"git {args[0]} exited with status {process.returncode}")
    return stdout


def write_json(path, value):
    path.write_text(json.dumps(value, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")


def case_id(row):
    return f"{row['nwo'].replace('/', '_')}_{row['pr_number']}-{row['head'][:8]}"


def materialize_snapshot(repo, base, merge_base, head):
    for name, ref in (("base", base), ("merge-base", merge_base), ("head", head)):
        git(repo, "update-ref", f"refs/aacr/{name}", ref)
    # Materialize both sides so the review server can operate offline.
    for ref in dict.fromkeys((base, merge_base, head)):
        git(repo, "checkout", "-q", "--detach", ref)


def configure_github_proxy():
    proxy = subprocess.run(
        ["git", "config", "--get-urlmatch", "http.proxy", "https://github.com"],
        capture_output=True, text=True, check=False,
    )
    if proxy.returncode == 0:
        GIT_ENV.update(
            GIT_CONFIG_COUNT="1",
            GIT_CONFIG_KEY_0="http.https://github.com.proxy",
            GIT_CONFIG_VALUE_0=proxy.stdout.rstrip("\n"),
        )


def snapshot(repo, row):
    owner, project = row["nwo"].split("/")
    base, head = row["base"], row["head"]
    git(repo, "init", "-q")
    git(repo, "remote", "add", "upstream", f"https://github.com/{owner}/{project}.git")
    attempts = ((4, False), (16, False), (64, False), (256, False), (1024, False), (1024, True))
    failures = []
    for depth, direct in attempts:
        try:
            git(repo, "fetch", "-q", "--no-tags", f"--depth={depth}", "upstream", base, head,
                direct=direct, timeout=480)
            merge_base = git(repo, "merge-base", base, head).decode().strip()
        except subprocess.TimeoutExpired as error:
            (repo / ".git" / "shallow.lock").unlink(missing_ok=True)
            failures.append(f"depth {depth}: {error}")
        except RuntimeError as error:
            failures.append(f"depth {depth}: {error}")
            if "not our ref" in str(error):
                break
        else:
            materialize_snapshot(repo, base, merge_base, head)
            return merge_base
    raise RuntimeError(f"{row['pr_url']}\n" + "\n".join(failures))


def convert(record):
    url = urlsplit(record["githubPrUrl"])
    match = PR_PATH.fullmatch(url.path)
    if url.scheme != "https" or url.netloc.lower() != "github.com" or not match:
        raise ValueError(f"Invalid AACR-Bench PR URL: {url.geturl()}")
    owner, name, number = match.groups()
    if {owner, name} & {".", ".."}:
        raise ValueError(f"Invalid repository: {owner}/{name}")
    base, head = record["source_commit"], record["target_commit"]
    if not all(re.fullmatch(r"[0-9a-f]{40}", value) for value in (base, head)):
        raise ValueError(f"Invalid AACR-Bench revision: {url.geturl()}")
    row = {"nwo": f"{owner}/{name}", "pr_number": int(number), "pr_url": url.geturl(),
           "base": base, "head": head, "source_split": SOURCE,
           "language": record["project_main_language"], "source_changed_lines": record["change_line_count"]}
    key = case_id(row)
    row.update(case_id=key, input_dir=f"inputs/{key}")
    findings = []
    for comment in record["comments"]:
        file = PurePosixPath(comment["path"])
        start, end = comment["from_line"], comment["to_line"]
        if (not file.parts or file.is_absolute() or ".." in file.parts or comment["side"] not in {"left", "right"}
                or not 1 <= start <= end or not comment["note"].strip()):
            raise ValueError(f"Invalid AACR-Bench reference: {key}")
        findings.append({"file": str(file), "start_line": start, "end_line": end,
                         "message": comment["note"], "severity": None, "category": comment["category"],
                         "context_required": CONTEXT[comment["context"]], "side": comment["side"],
                         "context_label": comment["context"], "is_ai_comment": comment["is_ai_comment"],
                         "source_model": comment["source_model"], "tp_fp": "tp", "scope": None})
    return row, {"pr_key": key, "source": SOURCE, "findings": findings}


def cached_snapshot(repo, cached, row):
    git(repo, "init", "-q")
    source = cached / ".git"
    destination = repo / ".git"
    # The official archives retain objects for the pinned PR commits. Initialize
    # a fresh config and skip cloning unrelated refs from their shallow history.
    for entry in (source / "objects").iterdir():
        if entry.name == "pack" or re.fullmatch(r"[0-9a-f]{2}", entry.name):
            copytree(entry, destination / "objects" / entry.name, dirs_exist_ok=True)
    if (source / "shallow").is_file():
        copy2(source / "shallow", destination / "shallow")
    merge_base = git(repo, "merge-base", row["base"], row["head"]).decode().strip()
    materialize_snapshot(repo, row["base"], merge_base, row["head"])
    return merge_base


def prepare_case(dataset, row, labels, snapshots=None):
    final = dataset / row["input_dir"]
    if final.exists():
        saved = json.loads((final / "pr.json").read_bytes())
        if any(saved.get(k) != v for k, v in row.items()):
            raise ValueError(f"Existing snapshot differs from AACR source: {final}")
        return saved
    with TemporaryDirectory(prefix=f"{row['case_id']}.", dir=dataset) as scratch:
        case = Path(scratch) / "case"
        repo = case / "repo"
        repo.mkdir(parents=True)
        cached = snapshots / row["nwo"].replace("/", "__") if snapshots else None
        if cached and cached.is_dir():
            merge_base = cached_snapshot(repo, cached, row)
        else:
            merge_base = snapshot(repo, row)
        pair = (merge_base, row["head"])
        patch = git(repo, "diff", "--no-ext-diff", "--no-textconv", "--find-renames", "--binary", *pair)
        if not patch:
            raise ValueError(f"Empty AACR-Bench patch: {row['case_id']}")
        changes = git(repo, "diff", "--no-ext-diff", "--no-renames", "--numstat", "-z", *pair)
        rows = [entry.decode(errors="surrogateescape").split("\t", 2) for entry in changes.split(b"\0") if entry]
        line_counts = [sum(int(item[column]) for item in rows if item[column].isdigit()) for column in (0, 1)]
        docs_only = all(PurePosixPath(item[2]).suffix.lower() in DOC_SUFFIXES for item in rows)
        anchors = {}
        for finding in labels["findings"]:
            ref = merge_base if finding["side"] == "left" else row["head"]
            location = (ref, finding["file"])
            if location not in anchors:
                anchors[location] = len(git(repo, "show", f"{ref}:{finding['file']}").splitlines())
            if finding["end_line"] > anchors[location]:
                raise ValueError(f"Reference extends beyond its frozen file: {row['case_id']} {finding['file']}")
        info = {**row, "merge_base": merge_base, "docs_only": docs_only,
                "lines_added": line_counts[0], "lines_removed": line_counts[1]}
        (case / "diff.patch").write_bytes(patch)
        write_json(case / "pr.json", info)
        case.rename(final)
        return info


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("aacr", type=Path, help="Pinned AACR-Bench Git checkout, or prepared metadata directory")
    parser.add_argument("output", type=Path, help="New dataset directory, or JSON output for --catalog-only")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--catalog-only", action="store_true")
    mode.add_argument("--metadata-only", action="store_true", help="Export all labels and pinned source without fetching repositories")
    parser.add_argument("--case", action="append", default=[], help="Select owner/repo#number. Repeat to make a subset.")
    parser.add_argument("--snapshot-cache", type=Path, help="Directory of extracted AACR repository archives (owner__repo)")
    parser.add_argument("--jobs", type=int, default=3)
    args = parser.parse_args()
    if args.output.exists() or args.jobs < 1:
        parser.error("Choose a new output path and at least one worker")
    configure_github_proxy()
    portable = args.aacr / "positive_samples.json"
    if portable.is_file():
        source = portable.read_bytes()
        license_data = (args.aacr / "AACR_BENCH_LICENSE").read_bytes()
    else:
        source = git(args.aacr, "show", f"{AACR_COMMIT}:{LABEL_FILE}")
        license_data = git(args.aacr, "show", f"{AACR_COMMIT}:LICENSE")
    if sha256(source).hexdigest() != SOURCE_SHA256:
        parser.error("AACR reference file does not match the pinned release")
    records = [convert(record) for record in json.loads(source)]
    keys = {f"{row['nwo'].lower()}#{row['pr_number']}": (row, labels) for row, labels in records}
    if len(keys) != len(records):
        parser.error("Duplicate PR identifiers in AACR-Bench")
    try:
        selected = [keys[case.casefold()] for case in args.case] if args.case else records
    except KeyError as error:
        parser.error(f"Unknown AACR-Bench PR {error}")
    if len({row['case_id'] for row, _ in selected}) != len(selected):
        parser.error("Select each PR at most once")
    findings = [finding for _, ref in selected for finding in ref["findings"]]
    summary = {"dataset": SOURCE, "aacr_bench_commit": AACR_COMMIT, "source_data_sha256": SOURCE_SHA256,
               "pull_requests": len(selected), "positive_findings": len(findings),
               "finding_context": dict(Counter(f["context_label"] for f in findings)),
               "languages": dict(Counter(row["language"] for row, _ in selected))}
    catalog = {"summary": summary, "cases": [
        {**row, "reference_count": len(labels["findings"]),
         "reference_contexts": dict(Counter(f["context_label"] for f in labels["findings"]))}
        for row, labels in selected]}
    if args.catalog_only:
        write_json(args.output, catalog)
        return

    staging = args.output.with_name(f".{args.output.name}.partial")
    (staging / "labels").mkdir(parents=True, exist_ok=True)
    for row, labels in selected:
        write_json(staging / "labels" / f"{row['case_id']}.json", labels)
    write_json(staging / "summary.json", summary)
    (staging / "AACR_BENCH_LICENSE").write_bytes(license_data)
    if args.metadata_only:
        (staging / "positive_samples.json").write_bytes(source)
        write_json(staging / "catalog.json", catalog)
        staging.rename(args.output)
        print(json.dumps(summary, ensure_ascii=False), flush=True)
        return

    (staging / "inputs").mkdir(exist_ok=True)
    results = {}
    errors = {}
    with ThreadPoolExecutor(max_workers=args.jobs) as pool:
        tasks = {pool.submit(prepare_case, staging, row, labels, args.snapshot_cache): row["case_id"]
                 for row, labels in selected}
        for task in as_completed(tasks):
            key = tasks[task]
            try:
                results[key] = task.result()
            except Exception as error:
                errors[key] = str(error)
                print(f"FAILED {key}: {error}", flush=True)
            else:
                print(f"Verified snapshot {key}", flush=True)
    failures = staging / "snapshot-failures.json"
    if errors:
        write_json(failures, errors)
        raise SystemExit(f"{len(errors)} snapshots failed. Rerun the same command to resume {staging}")
    failures.unlink(missing_ok=True)
    write_json(staging / "manifest.json", [results[row["case_id"]] for row, _ in selected])
    staging.rename(args.output)
    print(json.dumps(summary, ensure_ascii=False), flush=True)


if __name__ == "__main__":
    main()
