"""PR-level synthesis for FlashCodeReview with or without the Scenario Agent."""

import json
import sys
from concurrent.futures import ThreadPoolExecutor
from copy import deepcopy
from time import monotonic

from alignment import align_case
from consolidation import annotate, apply
from context_review import (
    collect_regions,
    generate,
    measure,
    requests_for,
    retrieve,
    verify,
)
from gap_review import discover
from qualification import classify
from synthesis import consolidate, select_report
from transport import SourceError, Transport, add_stage, emit


def select_findings(original, classification, stage, rejected=()):
    comments, cutoff, labels, usage = classification
    result = deepcopy(original)
    result["report"]["comments"] = [
        comment
        for i, comment in enumerate(comments)
        if (
            labels.get(i) not in rejected
            if i < cutoff
            else labels.get(i) in ("accept", "plausible")
        )
    ]
    add_stage(result, stage, usage)
    return result


def synthesize_pr(report, task, transport, workers, trace_enabled):
    started = monotonic()
    original = {"report": report, "elapsed_seconds": report["elapsed_seconds"]}
    trace = [] if trace_enabled else None
    previous_paths = {}
    if trace is not None:
        try:
            names = transport.diff("renames").split("\0")
        except SourceError:
            names = []
        previous_paths = {
            names[i + 2]: names[i + 1] for i in range(0, len(names) - 1, 3)
        }

    # Consolidate agent findings while the gap review checks for missed issues.
    initial_review = annotate(transport, transport, report, initial=True, workers=workers)
    screened_findings = apply(original, initial_review, "noise")
    with ThreadPoolExecutor(max_workers=1) as pool:
        consolidation_task = pool.submit(
            consolidate, report["comments"], initial_review, transport, report, transport
        )
        gap_findings, gap = measure(
            lambda usage: discover(
                transport,
                report,
                report["comments"],
                screened_findings["report"]["comments"],
                task,
                transport,
                usage,
                trace,
                previous_paths,
            )
        )
        synthesis = consolidation_task.result()
    synthesis["gap"] = {"extra": gap_findings, "gap_usage": gap}
    pooled_findings = select_report(original, screened_findings, synthesis, split=False, gap=True)

    def review_additional_context(usage):
        regions, paths = collect_regions(transport, pooled_findings["report"])
        references = retrieve(transport, regions)
        requests = list(requests_for(regions, paths, references, task))
        context_candidates = generate(
            transport,
            regions,
            requests,
            pooled_findings["report"]["comments"],
            usage,
            workers,
            trace,
            previous_paths,
        )
        return context_candidates, requests

    (context_candidates, requests), generation = measure(review_additional_context)
    verified_indices, verification = measure(
        lambda usage: verify(transport, context_candidates, requests, usage, workers)
    )
    # Keep the unverified candidates separate for the qualification step.
    raw, verified = deepcopy(pooled_findings), deepcopy(pooled_findings)
    raw["report"]["comments"].extend(candidate["finding"] for candidate in context_candidates)
    verified["report"]["comments"].extend(context_candidates[i]["finding"] for i in verified_indices)
    add_stage(raw, "additional_context_review", generation)
    add_stage(verified, "additional_context_review", generation)
    add_stage(verified, "additional_evidence_filter", verification)
    aligned, _ = align_case(
        pooled_findings,
        {"context-raw": raw, "context-verified": verified},
        transport,
        transport,
        True,
    )
    verified_pool, candidate_pool = aligned["context-verified"], aligned["context-raw"]
    qualification = classify(transport, verified_pool, candidate_pool, transport)
    eligible_findings = select_findings(
        verified_pool, qualification, "review_qualification", rejected={"reject", "advisory"}
    )
    duplicates = annotate(
        transport, transport, eligible_findings["report"], initial=False, workers=workers
    )
    deduplicated = apply(eligible_findings, duplicates, "dedup")
    targeted = apply(eligible_findings, duplicates, "targeted")
    recheck = classify(transport, targeted, deduplicated, transport, recheck=True)
    final_report = select_findings(targeted, recheck, "qualification_recheck")["report"]
    if trace is not None:
        final_report["supplemental_evidence_trace"] = trace
    final_report["elapsed_seconds"] = report["elapsed_seconds"] + monotonic() - started
    phases = {
        "initial consolidation": initial_review["usage"],
        "semantic synthesis": synthesis["stage"],
        "gap review": gap,
        "context review": generation,
        "context verification": verification,
        "qualification": qualification[3],
        "deduplication": duplicates["usage"],
        "recheck": recheck[3],
    }
    for phase, usage in phases.items():
        if usage["errors"]:
            final_report.setdefault("warnings", []).append(
                f"{phase}: {len(usage['errors'])} incomplete response(s)."
            )
    return final_report


if __name__ == "__main__":
    input_data = json.loads(sys.stdin.readline())
    transport = Transport()
    result = synthesize_pr(
        input_data["report"],
        input_data["task"],
        transport,
        input_data["workers"],
        input_data["trace"],
    )
    emit({"report": result})
    transport.reader.join()
