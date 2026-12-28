# AACR-Bench v2 evaluation

The runner prepares Git snapshots for FCR, and the pinned official evaluator compares the resulting comments with the reference set.

## Prepare and run

Use Bash, Python 3.12 or later, Go and Git on macOS or Linux. From the repository root, prepare the pinned AACR evaluator and its environment.

```bash
mkdir -p data
git clone https://github.com/alibaba/aacr-bench.git data/aacr-bench-official
git -C data/aacr-bench-official checkout c99d126f17ada739d2b4d51d814b6c62a2aa4ab9
python3 -m venv data/aacr-bench-official/evaluation/.venv
data/aacr-bench-official/evaluation/.venv/bin/python -m pip install \
  -r data/aacr-bench-official/evaluation/requirements.txt
```

Prepare the full 151-PR manifest from the pinned dataset.

```bash
python3 bench/prepare_aacr.py data/aacr-bench-official data/aacr-bench-v2 --jobs 3
```

If Git objects are unavailable, `bench/prepare_cache.py` can restore pinned repository archives. Pass the cache directory to `bench/prepare_aacr.py --snapshot-cache`.

Set `DEEPSEEK_API_KEY` before review and scoring. The measured build used Go 1.25.6 on macOS arm64. The review accepts equivalent builds on the supported Go versions and platforms.

```bash
GOTOOLCHAIN=go1.25.6 go build -trimpath -buildvcs=false -o bin/flashreview ./cmd/flashreview

python3 bench/run.py --dataset data/aacr-bench-v2 --jobs 24 --check
python3 bench/run.py --dataset data/aacr-bench-v2 --jobs 24 --concurrency 8 \
  --model deepseek-flash --results runs/aacr-fcr-full
python3 bench/score.py runs/aacr-fcr-full --judge-model deepseek-flash --judge-jobs 8
```

The runner fingerprints the manifest, scope and binary. Use `--resume` with the same inputs and settings to reuse terminal results. Within each repository, PRs run in manifest order. The runner records per-PR reports and a summary with completion, wall time and provider-reported token counts. The official evaluator scores file-level precision, recall and F1. Its generated-comment adapter uses head-side anchors. Old-side findings remain available in the native review reports. Use `bench/score.py --mock` for an offline scoring check.
