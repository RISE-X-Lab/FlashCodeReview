# FlashCodeReview benchmark presets

Run these commands from the repository root on Linux or macOS with Git, Python 3.12+ and Go 1.23+. The presets use the bundled prompts and the provider’s model alias. Scores can vary from the [reported results](results/flashcodereview-table-1.csv).

| Benchmark | Review and cost | Quality | Presets |
|---|---|---|---|
| [SWE-PRBench](https://huggingface.co/datasets/foundry-ai/swe-prbench/tree/b87f5797aef3ed2c3153bb1304ea4d801d36ba6e) | 100 PRs, `paper` | Official evaluator on 97 PRs with eligible references | [Review](suites/swe-prbench/review.args) · [Score](suites/swe-prbench/score.args) |
| [LegoReview-Bench](https://huggingface.co/datasets/Lego-X/LegoReview-Bench/tree/b8cc5924d9da851e9f2975515cd452d062f3058d) | 75 PRs, `test` | Finding-level macro precision, recall and F1 across 64 defect and 11 clean PRs | [Review](suites/legoreview-bench/review.args) · [Score](suites/legoreview-bench/score.args) |

See the separate [AACR-Bench v2 guide](../docs/evaluation.md#prepare-and-run) and [benchmark settings](../docs/benchmarks.md).

## Prepare and verify

Preparation downloads the public inputs. The reviewer gets the frozen Git history for the change, the PR title and the description. The adapters reserve reference findings for scoring. The runner limits the title and description to 16,384 UTF-8 bytes and records any truncation in `manifest.json`. The `--check` commands verify the snapshots without contacting a model.

```sh
mkdir -p bin data runs
go build -trimpath -o bin/flashreview ./cmd/flashreview

python3 bench/prepare_swe_prbench.py data/swe-prbench --split paper --jobs 6
python3 bench/run.py @bench/suites/swe-prbench/review.args --check

python3 bench/prepare_legoreview.py data/legoreview-bench --jobs 4
python3 bench/run.py @bench/suites/legoreview-bench/review.args --check
```

Keep each dataset directory intact. SWE-PRBench shares Git objects across cases. LegoReview-Bench uses two synthetic commits per PR, verifies the published trees and patch, and retains the upstream commit IDs in the manifest. Gitlinks are preserved. The published bundles omit two external symlinks in `BCR-5327` and three in `BCR-5366`. The adapter checks every available path for those snapshots. To use an existing LegoReview dataset checkout, pass `--source /path/to/checkout` to both preparation and scoring.

## Review

Set `DEEPSEEK_API_KEY` in your environment before review and scoring. Both stages can incur API charges. The paper used DeepSeek-V4.1-Flash with thinking disabled. The presets use `deepseek-flash` at the official DeepSeek endpoint. Each agent can request one follow-up batch per group. The runner allows 30 minutes per PR, 5 minutes per request and up to 16,384 output tokens per request.

The SWE-PRBench FCR run manifests specify four concurrent PRs and up to six concurrent group workers per PR. The LegoReview-Bench preset uses the same limits as replay defaults. We could not verify the original FCR worker counts for that dataset.

```sh
profile=fcr-sa
python3 bench/run.py @bench/suites/swe-prbench/review.args \
  --profile "$profile" --results "runs/swe-prbench-$profile"
python3 bench/run.py @bench/suites/legoreview-bench/review.args \
  --profile "$profile" --results "runs/legoreview-bench-$profile"
```

The example runs FlashCodeReview (w/ SA). Use `profile=fcr` for FlashCodeReview with the General Agent alone. Keep the same profile when scoring. To continue an interrupted review, replace `--results` with `--resume` and keep the same directory and configuration. For a smoke test, append `--count 1` after the preset and use a separate output directory.

Each run records the model and settings in `run.json`, per-PR reports in `reviews/`, and mean wall time and observed tokens per attempted PR in `summary.json`. Check `requests_without_usage` before comparing token totals. Preparation and judging are excluded from review cost.

## Score SWE-PRBench

```sh
git clone https://github.com/FoundryHQ-AI/swe-prbench.git data/swe-prbench-official
git -C data/swe-prbench-official checkout 379f0bfd8978a1734cd8399e115d04d4fdceeb89
python3 -m venv data/swe-prbench-venv
data/swe-prbench-venv/bin/python -m pip install -r data/swe-prbench-official/requirements.txt
data/swe-prbench-venv/bin/python bench/score_swe_prbench.py \
  "runs/swe-prbench-$profile" @bench/suites/swe-prbench/score.args
```

The [judge configuration](swe_prbench_judge.example.yaml) reads the key from the environment. The pinned evaluator uses a shared CPU instance of `all-mpnet-base-v2`. The output `swe-prbench-score.json` lists the three PRs without eligible human comments under `excluded_quality_cases`. All 100 attempts contribute to review cost.

## Score LegoReview-Bench

```sh
git clone https://github.com/LegoX/LegoReview.git data/legoreview-official
git -C data/legoreview-official checkout 2561ba6945e26b0cc7c0c5e0d38e6f4fb4a5b726
python3 -m venv data/legoreview-venv
data/legoreview-venv/bin/python -m pip install pyarrow httpx openai tqdm
data/legoreview-venv/bin/python bench/score_legoreview.py \
  "runs/legoreview-bench-$profile" @bench/suites/legoreview-bench/score.args
```

The scorer verifies the 430 published findings and uses the [pinned matcher](https://github.com/LegoX/LegoReview/blob/2561ba6945e26b0cc7c0c5e0d38e6f4fb4a5b726/benchmark_eval/martian_bench/repo/offline/code_review_benchmark/step3_judge_comments.py) to compare each reference claim against each FCR comment on the same PR. The judge uses temperature zero and up to 36 simultaneous requests. Pair decisions are cached under `legoreview-pairs/`. Rerun the command after an interruption or add `--offline` to require cached labels and judgments.

- On a defect PR, compute precision, recall and F1 from the matcher's TP, FP and FN counts. An empty report scores zero.
- On a clean PR with a complete review, recall is 1. Precision and F1 are 1 for zero findings and 0 for any finding, regardless of severity.
- Partial, failed and timed-out reviews receive zero for all three metrics. An unresolved judge request stops scoring so it can be retried.

Average each metric separately over all 75 PRs. In `legoreview-score.json`, `macro` holds fractions on a 0–1 scale, `cases` holds per-PR counts and scores, and `full_split` distinguishes a full evaluation from a subset.
