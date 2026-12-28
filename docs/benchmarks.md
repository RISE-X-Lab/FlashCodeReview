# Benchmark setup

The runner reviews frozen Git snapshots with FlashCodeReview. Pass a separate output directory for each run. The runner records the dataset, code revisions, binary hash, runtime, and model token usage.

| Dataset | Official data | Review input |
|---|---|---|
| AACR-Bench v2 | 151 PRs and 944 reference comments | The merge-base-to-head diff |
| SWE-Review-Bench | 1,384 candidate patches in three agent splits | The candidate diff and original issue description |
| SWE-PRBench | 350 PRs, including the 100-PR paper split | The merge-base-to-head diff, PR title, and description |
| LegoReview-Bench | 75 PRs, including 11 clean PRs | Baseline and target snapshots, PR title and description |

The preparation scripts pin the [AACR-Bench source revision](https://github.com/alibaba/aacr-bench/tree/c99d126f17ada739d2b4d51d814b6c62a2aa4ab9) and the [SWE-Review-Bench dataset revision](https://huggingface.co/datasets/Lego-X/SWE-Review-Bench/tree/4b3fdf8ba06bdf3f98947b5ae522b40d69b6b030).

## Paper results

[Table 1](../bench/results/flashcodereview-table-1.csv) contains the 18 reported rows for AACR-Bench v2, SWE-PRBench and LegoReview-Bench. The paper uses DeepSeek-V4.1-Flash with thinking disabled for review and judging. Time and tokens are means per PR. [Table 2](../bench/results/flashcodereview-table-2.csv) compares both configurations with OpenCodeReview on AACR-Bench v2 across five models.

The [README tables](../README.md#results) use OpenCodeReview as the baseline within each benchmark or model. F1 changes are percentage-point differences. Token and time changes are percentages relative to the baseline. Speedup equals the baseline time divided by the method's time. The tables round each change after calculating it from the CSV values. FlashCodeReview uses the General Agent alone (`--profile fcr`). FlashCodeReview (w/ SA) adds the Scenario Agent (`--profile fcr-sa`).

To regenerate the README tables, run `python3 tools/render_tables.py` with Google Chrome and the Python `playwright` package installed. For bar charts of the same data, run `python3 tools/render_results.py`. The script generates separate SVGs for [benchmarks](../assets/results-light.svg) and [models](../assets/models-light.svg) in light and dark themes.

Use the [SWE-PRBench and LegoReview-Bench presets](../bench/README.md) for preparation, review and scoring. SWE-Review-Bench evaluates candidate patches separately from SWE-PRBench.

## Local setup

Use Go 1.23 or newer, Git, and Python 3.12 or newer on macOS or Linux. Use `--profile fcr-sa` for both agents (default) or `--profile fcr` for the General Agent alone. The runner records the chosen profile and reuses it on resume. Follow the [AACR-Bench preparation guide](evaluation.md#prepare-and-run) to prepare AACR. For SWE-Review-Bench, install PyArrow in a virtual environment and run the preparation script.

```sh
mkdir -p data
python3 -m venv data/swe-venv
data/swe-venv/bin/python -m pip install pyarrow
data/swe-venv/bin/python bench/prepare_swe.py data/swe-review-bench --jobs 6
```

The SWE preparation verifies the official Parquet checksums and stores review inputs separately from the resolution labels in `labels/decision.json`. One bare Git object store per upstream repository shares the base and candidate objects. Each candidate patch is applied against its pinned base and written as a local child commit. Git can recount invalid hunk lengths while preserving the model-generated source lines. Issue contexts above 16 KiB have a truncation marker. The Parquet files retain the full text. The manifest lists reviewable snapshots. The preparation summary records any cases that could not be materialized.

Build the CLI and check the local snapshots. The checks use the Python standard library and Git and require no model credentials.

```sh
go build -trimpath -o bin/flashreview ./cmd/flashreview
python3 bench/run.py --dataset data/aacr-bench-v2 --jobs 8 --check
python3 bench/run.py --dataset data/swe-review-bench --jobs 8 --check
```

## Run reviews

Both profiles perform PR-level synthesis independently for each PR. Use `--resume` with the same binary and settings to continue an interrupted run.

Configure the chosen model provider as described in the [quick start](../README.md#quick-start). Use `--count 10` for a smoke run or omit it to process the whole prepared manifest. For SWE-Review-Bench, `--jobs` schedules independent candidates and `--split` selects a generator split, such as `glm5_500`.

```sh
python3 bench/run.py --dataset data/aacr-bench-v2 --count 10 --jobs 6 --results runs/aacr-smoke
python3 bench/run.py --dataset data/swe-review-bench --count 10 --jobs 6 --results runs/swe-smoke
```

The [AACR scoring adapter](evaluation.md#prepare-and-run) uses the pinned official evaluator for file-level precision, recall and F1. The SWE review runner records native findings and cost. SWE decision accuracy requires explicit `approve` or `request_changes` verdicts. Revision resolve rate also requires revised patches and SWE-bench test verification. [Official decision scoring](https://github.com/LegoX/SWE-Review/blob/95b652e095e5ac8f16f08ae52fd3b26513c56097/SWE-Review-Bench/compute_da.py) · [Revision verification](https://github.com/LegoX/SWE-Review/blob/95b652e095e5ac8f16f08ae52fd3b26513c56097/SWE-Review-Bench/reverify_revision.py)

## SWE-PRBench

The preparation command defaults to the official 100-PR paper split. Use `--split full` for all 350 PRs or `--count` or `--case` for a smaller set. The adapter checks the pinned source files, fetches the published base and head commits, records the merge base, and verifies that the official patch produces the expected head tree. Keep the dataset directory together so the snapshots can access their shared Git objects under `git/`. [Pinned dataset](https://huggingface.co/datasets/foundry-ai/swe-prbench/tree/b87f5797aef3ed2c3153bb1304ea4d801d36ba6e)

```sh
python3 bench/prepare_swe_prbench.py data/swe-prbench --jobs 6
python3 bench/run.py --dataset data/swe-prbench --jobs 6 --check
python3 bench/run.py @bench/suites/swe-prbench/review.args --profile fcr-sa --results runs/swe-prbench
```

Set `DEEPSEEK_API_KEY` in your environment for the example judge configuration. The scoring adapter downloads the published reference annotations separately and reports cases without eligible reference comments. It uses the upstream matcher and scoring formulas with one shared CPU instance of `all-mpnet-base-v2`. Old-side findings retain their file and text without a head-side line number. [Pinned SWE-PRBench harness](https://github.com/FoundryHQ-AI/swe-prbench/tree/379f0bfd8978a1734cd8399e115d04d4fdceeb89)

```sh
git clone https://github.com/FoundryHQ-AI/swe-prbench.git data/swe-prbench-official
git -C data/swe-prbench-official checkout 379f0bfd8978a1734cd8399e115d04d4fdceeb89
python3 -m venv data/swe-prbench-venv
data/swe-prbench-venv/bin/python -m pip install -r data/swe-prbench-official/requirements.txt

data/swe-prbench-venv/bin/python bench/score_swe_prbench.py runs/swe-prbench \
  --official data/swe-prbench-official --model-config bench/swe_prbench_judge.example.yaml \
  --judge-model deepseek_flash --jobs 2
```
