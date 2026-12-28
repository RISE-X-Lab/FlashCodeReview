#!/usr/bin/env python3
"""Run FlashCodeReview on a frozen benchmark dataset."""

import argparse
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
import fcntl
import json
import os
from pathlib import Path
import subprocess
from tempfile import mkdtemp
from threading import Lock
from time import monotonic
from urllib.parse import urlsplit

from common import AACR, DEEPSEEK, KEY_FILE, LEGO, REPOSITORY, SWE, SWE_PR, benchmark_manifest, digest, load, read_key, save, snapshot, verify


DEFAULT_PROFILE = "fcr-sa"
PROFILES = ("fcr", DEFAULT_PROFILE)
PROFILE_ALIASES = {"only-GA": "fcr", "flashcodereview": DEFAULT_PROFILE}


def parse_profile(name):
    profile = PROFILE_ALIASES.get(name, name)
    if profile not in PROFILES:
        raise argparse.ArgumentTypeError(f"Unknown profile {name!r}. Choose fcr or fcr-sa.")
    return profile


def run_case(config, row, results, env):
    key = row["case_id"]
    target = results / "reviews" / f"{key}.json"
    if target.exists():
        return load(target)
    repo = snapshot(Path(config["dataset"]), row)
    command = [
        config["binary"], "review", "--repo", str(repo), "--from", row["base"], "--to", row["head"],
        "--format", "json", "--model", config["model"], "--base-url", config["base_url"],
        "--concurrency", str(config["concurrency"]), "--follow-up-batches", str(config["supplement_batches"]),
        "--timeout", config["timeout"], "--request-timeout", config["request_timeout"],
        "--max-output-tokens", str(config["max_output_tokens"]),
    ]
    command.extend(["--method", config["method"]])
    if config["method"] == "fcr":
        if "profile" in config:
            command.extend(["--profile", config["profile"]])
        elif config["benchmark"] == AACR:
            command.append("--include-candidates")
    if config["benchmark"] in (SWE, SWE_PR, LEGO):
        command.extend(["--context-file", str(repo.with_name("background.txt"))])
    if config["scope_sha256"] is not None:
        command.extend(["--scope-file", str(results / "scope" / f"{key}.json")])
    started = monotonic()
    status, report, warning = "error", None, ""
    try:
        outcome = subprocess.run(command, env=env, capture_output=True, timeout=config["process_timeout"])
        if outcome.returncode in (0, 3):
            report = json.loads(outcome.stdout)
            status = "complete" if outcome.returncode == 0 else "partial"
            if report.get("schema_version") != 1 or report.get("status") != status or any(
                report.get(ref) != row[ref] for ref in ("base", "head", "merge_base")
            ) or ("profile" in config and report.get("profile") != config["profile"]):
                raise ValueError("Unexpected review schema, status, profile or commit range")
        else:
            warning = outcome.stderr.decode(errors="replace")[-3000:].strip() or f"Process exited with {outcome.returncode}"
    except subprocess.TimeoutExpired:
        status, warning = "timeout", "Review process exceeded its deadline"
    except (TypeError, ValueError, OSError) as error:
        status, report, warning = "error", None, str(error)
    result = {"case_id": key, "status": status, "elapsed_seconds": monotonic() - started, "report": report}
    if warning:
        result["error"] = warning
    save(target, result)
    return result


def summary(results):
    counts = Counter(row["status"] for row in results)
    stages = defaultdict(Counter)
    follow_up_batches = Counter()
    for row in results:
        report = row["report"] or {}
        for stage, usage in report.get("stages", {}).items():
            stages[stage].update(usage)
        follow_up_batches.update(group["supplement_batches"] for group in report.get("groups", []))
    counted = len(results)
    input_tokens = sum(stage["input_tokens"] for stage in stages.values())
    output_tokens = sum(stage["output_tokens"] for stage in stages.values())
    return {
        "attempted": counted, "completed": counts["complete"], "status_counts": counts,
        "requests_without_usage": sum(stage["requests_without_usage"] for stage in stages.values()),
        "mean_elapsed_seconds": sum(row["elapsed_seconds"] for row in results) / counted,
        "mean_input_tokens_observed": input_tokens / counted,
        "mean_output_tokens_observed": output_tokens / counted,
        "mean_total_tokens_observed": (input_tokens + output_tokens) / counted,
        "groups_by_supplement_batches": dict(sorted(follow_up_batches.items())),
        "stages": dict(stages),
    }


def select_comment_batch(settings, results, destination):
    by_case = {row["case_id"]: row for row in results}
    ordered = [by_case[key] for key in settings["case_ids"]]
    pools = []
    for result in ordered:
        report = result["report"]
        if report is None:
            pools.append([])
            continue
        selection_report = report["selection"]
        candidates = selection_report.get("candidates", [])
        if len(candidates) != selection_report["primary_candidates"] + selection_report["discovery_candidates"]:
            raise ValueError(f"Incomplete review candidate pool for {result['case_id']}")
        pools.append(candidates)
    selection = subprocess.run(
        [settings["binary"], "select-comments"], input=json.dumps(pools).encode(), capture_output=True,
        timeout=settings["process_timeout"],
    )
    if selection.returncode != 0:
        raise ValueError(selection.stderr.decode(errors="replace").strip() or "batch selection failed")
    selected = json.loads(selection.stdout)
    if not isinstance(selected, list) or len(selected) != len(ordered) or any(
        not isinstance(items, list) for items in selected
    ):
        raise ValueError("Unexpected batch selection output")
    for result, findings in zip(ordered, selected):
        if result["report"] is not None:
            result["report"]["comments"] = findings
            save(destination / "reviews" / f"{result['case_id']}.json", result)


def run(args, benchmark, rows, destination):
    binary = args.binary.resolve(strict=True)
    scope = load(args.scope_manifest) if args.scope_manifest else None
    settings = {
        "schema_version": 1, "benchmark": benchmark, "dataset": str(args.dataset),
        "manifest_sha256": digest(args.dataset / "manifest.json"), "case_ids": [row["case_id"] for row in rows],
        "binary": str(binary), "binary_sha256": digest(binary), "model": args.model, "base_url": args.base_url,
        "method": args.method, "jobs": args.jobs, "concurrency": args.concurrency, "supplement_batches": args.follow_up_batches,
        "timeout": "30m", "request_timeout": "5m", "process_timeout": 2100, "max_output_tokens": 16384,
        "scope_sha256": digest(args.scope_manifest) if args.scope_manifest else None,
    }
    if args.method == "fcr" and args.profile is not None:
        settings["profile"] = args.profile
    if args.scope_manifest and (not isinstance(scope, dict) or any(
        not isinstance(scope.get(key), list) or any(not isinstance(path, str) for path in scope[key])
        for key in settings["case_ids"]
    )):
        raise ValueError("Scope manifest must provide a list of exact paths for each selected case")
    if args.resume:
        previous = load(destination / "run.json")
        previous.setdefault("method", "legacy")
        if previous != settings:
            raise ValueError("The binary, dataset or settings changed since the interrupted run")
    else:
        (destination / "reviews").mkdir()
        if scope is not None:
            (destination / "scope").mkdir()
            for key in settings["case_ids"]:
                save(destination / "scope" / f"{key}.json", scope[key])
        save(destination / "run.json", settings)
    if scope is not None and any(load(destination / "scope" / f"{key}.json") != scope[key] for key in settings["case_ids"]):
        raise ValueError("Saved path scope has changed")

    env = os.environ.copy()
    if args.base_url.rstrip("/") == DEEPSEEK and not (env.get("FLASHREVIEW_API_KEY") or env.get("DEEPSEEK_API_KEY")):
        env["DEEPSEEK_API_KEY"] = read_key(args.key_file)
    if benchmark != AACR:
        buckets = [[row] for row in rows]
    else:
        repos = defaultdict(list)
        for row in rows:
            repos[row["nwo"]].append(row)
        buckets = repos.values()
    displayed = 0
    progress = Lock()

    def review_repository(repo_rows):
        nonlocal displayed
        results = []
        for row in repo_rows:
            result = run_case(settings, row, destination, env)
            results.append(result)
            with progress:
                displayed += 1
                print(f"{displayed}/{len(rows)} {row['case_id']} {result['status']} {result['elapsed_seconds']:.2f}s", flush=True)
        return results

    print(f"Results directory {destination}", flush=True)
    with ThreadPoolExecutor(max_workers=args.jobs) as pool:
        results = [result for bucket in pool.map(review_repository, buckets) for result in bucket]
    if args.method == "fcr" and benchmark == AACR and "profile" not in settings:
        select_comment_batch(settings, results, destination)
    save(destination / "summary.json", summary(results))


def main():
    parser = argparse.ArgumentParser(description=__doc__, fromfile_prefix_chars="@")
    parser.add_argument("--dataset", type=Path, required=True)
    parser.add_argument("--binary", type=Path, default=REPOSITORY / "bin/flashreview")
    parser.add_argument("--jobs", type=int, default=1, help="concurrent repositories for AACR or cases for other datasets")
    parser.add_argument("--count", type=int)
    parser.add_argument("--split", help="select a SWE-Review-Bench generator split or require a prepared PR split")
    parser.add_argument("--method", choices=("fcr", "legacy"), help="review method (default: fcr)")
    parser.add_argument("--profile", type=parse_profile, choices=PROFILES,
                        help="fcr runs FlashCodeReview (General Agent), fcr-sa runs FlashCodeReview (w/ SA) with both agents (default)")
    parser.add_argument("--model", default=os.getenv("FLASHREVIEW_MODEL", "deepseek-flash"))
    parser.add_argument("--base-url", default=os.getenv("FLASHREVIEW_BASE_URL", DEEPSEEK))
    parser.add_argument("--key-file", type=Path, default=KEY_FILE)
    parser.add_argument("--concurrency", type=int, default=8)
    parser.add_argument("--follow-up-batches", type=int, choices=range(4), default=1)
    parser.add_argument("--scope-manifest", type=Path, help="JSON mapping of case IDs to exact review paths")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--check", action="store_true", help="verify snapshots without calling a model")
    mode.add_argument("--results", type=Path, help="new results directory")
    mode.add_argument("--resume", type=Path, help="reuse terminal results from a matching run directory")
    args = parser.parse_args()
    if args.jobs < 1 or not 1 <= args.concurrency <= 32 or (args.count is not None and args.count < 1):
        parser.error("Invalid worker count, group concurrency or case count")
    args.dataset = args.dataset.resolve()
    try:
        previous = load(args.resume / "run.json") if args.resume else None
        if args.method is None:
            args.method = previous.get("method", "legacy") if previous is not None else "fcr"
        if args.method not in ("fcr", "legacy"):
            parser.error("Unknown review method in the run manifest")
        if args.method == "legacy" and args.profile is not None:
            parser.error("--profile requires --method fcr")
        if args.method == "fcr":
            if previous is not None:
                # Resumes use the recorded binary and its original profile spelling.
                saved = previous.get("profile")
                canonical = parse_profile(saved) if saved is not None else None
                if args.profile is None or args.profile == canonical:
                    args.profile = saved
            elif args.profile is None:
                args.profile = parse_profile(os.getenv("FLASHREVIEW_PROFILE", "").strip() or DEFAULT_PROFILE)
        if args.method != "legacy" and args.follow_up_batches != 1:
            parser.error(f"{args.method} allows one follow-up batch per agent per change group")
        endpoint = urlsplit(args.base_url)
        if endpoint.scheme not in {"http", "https"} or not endpoint.hostname or endpoint.username is not None or endpoint.query or endpoint.fragment:
            raise ValueError("Use an HTTP(S) model URL without credentials, query or fragment")
        benchmark, rows = benchmark_manifest(args.dataset, args.count, args.split)
        with ThreadPoolExecutor(max_workers=args.jobs) as pool:
            list(pool.map(lambda row: verify(args.dataset, row, benchmark), rows))
        if args.check:
            print(f"Verified {len(rows)} {benchmark} snapshots")
            return
        if args.resume:
            destination = args.resume.resolve(strict=True)
        elif args.results:
            destination = args.results.resolve()
            destination.mkdir(parents=True)
        else:
            parent = REPOSITORY / "runs"
            parent.mkdir(exist_ok=True)
            prefix = "aacr" if benchmark == AACR else "swe" if benchmark == SWE else benchmark
            destination = Path(mkdtemp(prefix=f"{prefix}-", dir=parent))
        with (destination / ".lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            run(args, benchmark, rows, destination)
    except (OSError, KeyError, ValueError, argparse.ArgumentTypeError, subprocess.SubprocessError) as error:
        parser.exit(1, f"{error}\n")


if __name__ == "__main__":
    main()
