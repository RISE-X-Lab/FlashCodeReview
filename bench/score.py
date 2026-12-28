#!/usr/bin/env python3
"""Score a FlashCodeReview run with the pinned official AACR-Bench evaluator."""

import argparse
from contextlib import nullcontext
import json
import os
from pathlib import Path
import subprocess
from tempfile import mkdtemp

from common import AACR, DEEPSEEK, KEY_FILE, REPOSITORY, digest, git, load, manifest, read_key, save
from judge_provider import deepseek_judge
from prepare_aacr import AACR_COMMIT, LABEL_FILE, SOURCE_SHA256


def export(run, target, rows, references):
    by_url = {row["githubPrUrl"]: row for row in references}
    dataset = target / "aacr_bench_v2.jsonl"
    missing = 0
    with dataset.open("w", encoding="utf-8") as out:
        for row in rows:
            key = row["case_id"]
            record = by_url[row["pr_url"]]
            if (row["base"], row["head"]) != (record["source_commit"], record["target_commit"]):
                raise ValueError(f"AACR reference commits do not match {key}")
            instance = {
                "instance_id": key, "repo": row["nwo"], "base_commit": row["base"], "head_commit": row["head"],
                "reference_comments": [
                    {"path": c["path"], "text": c["note"], "side": c["side"],
                     "start_line": c["from_line"], "end_line": c["to_line"]} for c in record["comments"]
                ],
            }
            out.write(json.dumps(instance, ensure_ascii=False) + "\n")
            result = load(run / "reviews" / f"{key}.json")
            if result["status"] == "timeout":
                missing += 1
                continue
            report = result["report"] or {}
            stages = report.get("stages", {}).values()
            # The official generated-comment adapter interprets every anchor as a head-side line.
            comments = [c for c in report.get("comments", []) if c["side"] == "new"]
            save(target / f"{key}.json", {
                "status": result["status"], "duration_seconds": result["elapsed_seconds"],
                "review": {"comments": comments, "summary": {
                    "input_tokens": sum(s["input_tokens"] for s in stages),
                    "output_tokens": sum(s["output_tokens"] for s in stages),
                }},
            })
    return dataset, missing


def score(args):
    run = args.run.resolve()
    settings = load(run / "run.json")
    cost = load(run / "summary.json")
    if settings["benchmark"] != AACR or settings["schema_version"] != 1:
        raise ValueError("Expected a FlashCodeReview AACR-Bench v2 run")
    dataset = Path(settings["dataset"])
    rows = manifest(dataset, len(settings["case_ids"]))
    if [row["case_id"] for row in rows] != settings["case_ids"] or digest(dataset / "manifest.json") != settings["manifest_sha256"]:
        raise ValueError("Recorded case IDs or dataset digest changed")
    if len(rows) != cost["attempted"]:
        raise ValueError("Expected terminal results for all recorded cases")

    official = args.official.resolve()
    source = official / LABEL_FILE
    metadata = load(dataset / "summary.json")
    if (metadata["aacr_bench_commit"] != AACR_COMMIT or metadata["source_data_sha256"] != SOURCE_SHA256
            or git(official, "rev-parse", "HEAD").decode().strip() != AACR_COMMIT or digest(source) != SOURCE_SHA256
            or git(official, "status", "--porcelain", "--untracked-files=no", "--", "evaluation")):
        raise ValueError("Expected a clean pinned AACR evaluator and reference data")
    evaluation = official / "evaluation"
    python = args.python.expanduser().absolute() if args.python else evaluation / ".venv/bin/python"
    if not python.is_file():
        raise ValueError(f"Install the official evaluation requirements into {evaluation / '.venv'} or pass --python")

    args.judge_url = args.judge_url.rstrip("/")
    env = {**os.environ, "JUDGE_CONCURRENCY": str(args.judge_jobs), "JUDGE_USE_MOCK": str(args.mock).lower()}
    key = ""
    if not args.mock:
        key = env.get("JUDGE_API_KEY", "").strip()
        if not key and args.judge_url == DEEPSEEK:
            key = env.get("DEEPSEEK_API_KEY", "").strip() or read_key(args.key_file)
        if not key:
            raise ValueError("Set JUDGE_API_KEY for the configured evaluator endpoint")
        env.update(JUDGE_API_KEY=key, JUDGE_MODEL=args.judge_model, JUDGE_BASE_URL=args.judge_url)
    adapted = not args.mock and args.judge_url == DEEPSEEK
    target = Path(mkdtemp(prefix="aacr-mock-" if args.mock else "aacr-judge-", dir=run))
    input_file, missing = export(run, target, rows, load(source))
    with deepseek_judge(key) if adapted else nullcontext(None) as relay:
        if relay:
            env.update(JUDGE_BASE_URL=relay[0], JUDGE_API_KEY=relay[1])
        subprocess.run([str(python), "-B", "-m", "pipeline", "run", "--stage", "eval",
                        "--reviewer", "ocr", "--dataset", str(input_file), "--results-dir", str(target)],
                       cwd=evaluation, env=env, check=True)

    (official_result,) = target.glob("metrics_ocr_*.json")
    result = load(official_result)
    values = result["summary"]
    if values["evaluated_instances"] != len(rows) - missing or values["missing_instances"] != missing:
        raise ValueError(f"Official evaluator did not score the expected samples in {official_result}")
    if any(c.get("judge_reason", "").startswith("评估过程出错:")
           for row in result["eval_res"] for c in row["generated_comments"]):
        raise ValueError(f"The evaluator recorded judge failures in {official_result}")
    scores = {
        **cost, "evaluator_revision": AACR_COMMIT, "judge_mode": "mock" if args.mock else "model",
        "judge_model": None if args.mock else args.judge_model, "judge_jobs": args.judge_jobs,
        "judge_thinking": "disabled" if adapted else None, "evaluated_prs": values["evaluated_instances"],
        "missing_prs": missing, "precision": values["file_semantic_match_rate"],
        "recall": values["file_semantic_recall_rate"], "f1": values["balanced_score"],
    }
    save(target / "summary.json", scores)
    print(f"Summary {target / 'summary.json'}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("run", type=Path)
    parser.add_argument("--official", type=Path, default=REPOSITORY / "data/aacr-bench-official")
    parser.add_argument("--python", type=Path, help="Python with the official evaluator requirements")
    parser.add_argument("--mock", action="store_true", help="offline integration check")
    parser.add_argument("--key-file", type=Path, default=KEY_FILE)
    parser.add_argument("--judge-model", default=os.getenv("JUDGE_MODEL", "deepseek-flash"))
    parser.add_argument("--judge-url", default=os.getenv("JUDGE_BASE_URL", DEEPSEEK))
    parser.add_argument("--judge-jobs", type=int, default=os.getenv("JUDGE_CONCURRENCY", "3"))
    args = parser.parse_args()
    if args.judge_jobs < 1:
        parser.error("judge jobs must be positive")
    try:
        score(args)
    except (OSError, KeyError, ValueError, subprocess.SubprocessError) as error:
        parser.exit(1, f"{error}\n")


if __name__ == "__main__":
    main()
