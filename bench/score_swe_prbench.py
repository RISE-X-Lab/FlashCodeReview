#!/usr/bin/env python3
"""Score repository-based FCR reviews with the pinned SWE-PRBench harness."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager, nullcontext
from pathlib import Path
import re
import subprocess
import sys
from tempfile import TemporaryDirectory
from threading import Lock
from unittest.mock import patch

from common import DEEPSEEK, SWE_PR, fetch_file, git, load, pr_run_results, save, snapshot, verify
from judge_provider import deepseek_judge
from prepare_swe_prbench import SWE_REVISION, swe_url

OFFICIAL_REVISION = "379f0bfd8978a1734cd8399e115d04d4fdceeb89"
SEVERITY = {"critical": "P0", "high": "P1", "medium": "P2", "low": "P2"}
NEW_HUNK = re.compile(rb"^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@", re.MULTILINE)
CONFIG = "repository"


def new_ranges(repo, row, path):
    diff = git(repo, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames",
               "--unified=0", row["merge_base"], row["head"], "--", f":(literal){path}")
    return [(int(start), int(start) + (int(count) if count else 1)) for start, count in NEW_HUNK.findall(diff)]


def reference_comments(dataset, key):
    name = f"{key}_human.json"
    labels = dataset / "labels" / name
    fetch_file(labels, swe_url(f"annotations/{name}"))
    annotation = load(labels)
    if annotation.get("task_id", key) != key:
        raise ValueError(f"Annotation identifies a different PR for {key}")
    substantive = set(annotation.get("substantive_comment_ids") or [])
    ground_truth = [c for c in annotation["comments"] if (
        c["comment_id"] in substantive if substantive else c.get("is_initiating_comment")
    )]
    if len({c["comment_id"] for c in ground_truth}) != len(ground_truth):
        raise ValueError(f"Repeated reference comments for {key}")
    return ground_truth


@contextmanager
def shared_embeddings():
    import sentence_transformers
    import torch
    from eval_harness.matching import SEMANTIC_EMBEDDING_MODEL, _get_embedding_model

    torch.set_num_threads(2)
    model_type = sentence_transformers.SentenceTransformer
    model = model_type(SEMANTIC_EMBEDDING_MODEL, device="cpu")
    encode_lock = Lock()

    class SharedEmbedding:
        def encode(self, *args, **kwargs):
            with encode_lock:
                return model.encode(*args, **kwargs)

    embedding = SharedEmbedding()

    def load_embedding(name, *args, **kwargs):
        if name == SEMANTIC_EMBEDDING_MODEL and not args and not kwargs:
            return embedding
        return model_type(name, *args, **kwargs)

    # The pinned scorer calls the constructor in each similarity calculation.
    with patch.object(sentence_transformers, "SentenceTransformer", load_embedding):
        _get_embedding_model.cache_clear()
        try:
            yield
        finally:
            _get_embedding_model.cache_clear()


def evaluate(dataset, row, result, ground_truth, router, judge_model, pipeline_version):
    from eval_harness.assembler import assemble_eval_result
    from eval_harness.judge import run_judge
    from eval_harness.schema import AgentComment, AgentOutput, EvalInput
    from eval_harness.scorer import compute_dimension_scores

    key = row["case_id"]
    repo = snapshot(dataset, row)
    verify(dataset, row, SWE_PR)
    human_ids = {c["comment_id"] for c in ground_truth}
    inputs = EvalInput(
        task_id=key, pr_number=row["pr_number"], repo=row["nwo"], config_name=CONFIG,
        rendered_context=repo.with_name("background.txt").read_text(encoding="utf-8"),
        total_tokens=0, pipeline_version=pipeline_version, difficulty=row["difficulty"],
        pr_type=row["pr_type"], language=row["language"],
        diff_patch=repo.with_name("diff.patch").read_text(encoding="utf-8", errors="replace"),
        human_comments=ground_truth,
        has_severity_annotations=any(c.get("severity") for c in ground_truth),
    )
    report = result["report"] or {}
    ranges = {}
    comments = []
    for index, finding in enumerate(report.get("comments") or []):
        path = finding["path"]
        line = finding["start_line"] if finding["side"] == "new" else None
        if line is not None and path not in ranges:
            ranges[path] = new_ranges(repo, row, path)
        outside = line is not None and not any(start <= line < stop for start, stop in ranges[path])
        comments.append(AgentComment(
            comment_id=f"{key}_{CONFIG}_{index}", body=finding["content"], file_reference=path,
            line_reference=line, severity_claim=SEVERITY.get(finding.get("severity")), is_outside_diff=outside,
        ))
    agent = AgentOutput(task_id=key, config_name=CONFIG, model="flashcodereview", raw_response="",
                        comments=comments, parse_success=result["status"] in {"complete", "partial"},
                        parse_error=result.get("error"))
    judgment = run_judge(inputs, agent, judge_model, router)
    if judgment.judge_prompt_version.endswith("+fallback") or (
        {c.comment_id for c in judgment.human_comment_statuses} != human_ids
        or {c.comment_id for c in judgment.agent_classifications} != {c.comment_id for c in comments}
    ):
        raise ValueError(f"Judge returned incomplete results for {key}")
    scores = compute_dimension_scores(inputs, agent, judgment)
    evaluated = assemble_eval_result(inputs, agent, judgment, scores, agent.model)
    print(f"{key}: {evaluated.caught_human_comments}/{evaluated.total_human_comments} reference comments matched", flush=True)
    return evaluated


def score(args):
    settings, cost, cases = pr_run_results(args.run, SWE_PR)
    dataset = Path(settings["dataset"])
    metadata = load(dataset / "manifest.json")
    if metadata["source_revision"] != SWE_REVISION:
        raise ValueError("Unexpected SWE-PRBench dataset revision")
    official = args.official.resolve(strict=True)
    if git(official, "rev-parse", "HEAD").decode().strip() != OFFICIAL_REVISION or git(
        official, "status", "--porcelain", "--untracked-files=no", "--", "eval_harness", "pipeline_version.txt",
    ):
        raise ValueError(f"Expected a clean SWE-PRBench harness at {OFFICIAL_REVISION}")
    sys.path.insert(0, str(official))
    from eval_harness.aggregate import generate_eval_report
    from eval_harness.model_clients import ModelRouter

    router = ModelRouter.from_config_file(str(args.model_config))
    endpoint = router.resolve_endpoint(args.judge_model)
    if not endpoint.api_key:
        raise ValueError("Set the API key environment variable in the judge model configuration")
    selected, excluded = [], {}
    with ThreadPoolExecutor(max_workers=args.jobs) as pool:
        references = pool.map(lambda pair: reference_comments(dataset, pair[0]["case_id"]), cases)
        for (row, result), ground_truth in zip(cases, references, strict=True):
            if not ground_truth:
                excluded[row["case_id"]] = "Published human annotation contains no eligible reference comments"
            else:
                selected.append((row, result, ground_truth))
    if not selected:
        raise ValueError("No selected SWE-PRBench cases have eligible reference comments")

    pipeline = (official / "pipeline_version.txt").read_text(encoding="utf-8").strip()
    direct_deepseek = endpoint.provider == "deepseek" and (endpoint.base_url or "").rstrip("/") == DEEPSEEK
    relay = deepseek_judge(endpoint.api_key) if direct_deepseek else nullcontext(None)
    with relay as connection, shared_embeddings(), ThreadPoolExecutor(max_workers=args.jobs) as pool:
        if connection:
            url, key = connection
            router.models[args.judge_model].model_cfg.update(base_url=url, api_key=key)
        evaluations = list(pool.map(
            lambda item: evaluate(dataset, *item, router, args.judge_model, pipeline), selected,
        ))
    output = args.output or args.run / "swe-prbench-score.json"
    output.parent.mkdir(parents=True, exist_ok=True)
    with TemporaryDirectory() as temporary:
        report = generate_eval_report(evaluations, str(Path(temporary) / "official.json"))
    report.update(total_prs=len(evaluations), dataset_revision=SWE_REVISION, harness_revision=OFFICIAL_REVISION,
                  judge_model=args.judge_model, judge_provider=endpoint.provider, judge_model_id=endpoint.model,
                  review_model=settings["model"], review_cost=cost, excluded_quality_cases=excluded,
                  embedding_execution="shared CPU encoder", judge_thinking="disabled" if direct_deepseek else None)
    save(output, report)
    print(f"Summary {output}")


def main():
    parser = argparse.ArgumentParser(description=__doc__, fromfile_prefix_chars="@")
    parser.add_argument("run", type=lambda value: Path(value).resolve())
    parser.add_argument("--official", type=Path, required=True, help="checkout of the pinned upstream evaluation harness")
    parser.add_argument("--model-config", type=Path, required=True, help="upstream judge endpoint YAML")
    parser.add_argument("--judge-model", required=True, help="judge alias from the endpoint YAML")
    parser.add_argument("--jobs", type=int, default=1)
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()
    if args.jobs < 1:
        parser.error("--jobs must be positive")
    try:
        score(args)
    except (OSError, KeyError, ValueError, ImportError, RuntimeError, subprocess.SubprocessError) as error:
        parser.exit(1, f"{error}\n")


if __name__ == "__main__":
    main()
