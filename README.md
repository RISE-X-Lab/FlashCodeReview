<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/header-dark.png">
    <img src="assets/header-light.png" width="920" alt="FlashCodeReview: Efficient Agentic Code Review with Breadth-First Reasoning">
  </picture>
</p>

<p align="center">
  <a href="https://arxiv.org/abs/2612.45092"><img src="assets/arxiv.svg" alt="arXiv 2612.45092"></a>
  <a href="go.mod"><img src="assets/go.svg" alt="Go 1.23 or later"></a>
  <a href="review/v2/postprocess"><img src="assets/python.svg" alt="Python 3.10 or later"></a>
  <a href="docs/go-api.md"><img src="assets/api.svg" alt="Chat Completions API"></a>
</p>
<p align="center">
  <a href="https://arxiv.org/pdf/2612.45092">Paper (PDF)</a> &nbsp;·&nbsp;
  <a href="#method">Method</a> &nbsp;·&nbsp;
  <a href="#results">Results</a> &nbsp;·&nbsp;
  <a href="#reproduction">Reproduction</a> &nbsp;·&nbsp;
  <a href="#quick-start">Quick start</a> &nbsp;·&nbsp;
  <a href="docs/go-api.md">Go API</a> &nbsp;·&nbsp;
  <a href="#citation">Citation</a>
</p>

**FlashCodeReview** uses breadth-first reasoning for code review. It gathers the diff and its relevant dependencies before the General Agent starts reviewing. **FlashCodeReview (w/ SA)** adds a Scenario Agent that examines the same evidence in parallel to find regressions.

<a id="how-flashcodereview-works"></a>

## Method

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/flashcodereview-method-dark.png">
    <img src="assets/flashcodereview-method.png" width="1120" alt="From depth-first to breadth-first reasoning. In FlashCodeReview (w/ SA), the General Agent and Scenario Agent review the same evidence in parallel for each change group. Verified findings are merged into one PR report.">
  </picture>
</p>

1. **File grouping and initial evidence.** FlashCodeReview groups changed files by feature and reviews the groups in parallel. Each group starts with its diff, the code around each edit, and relevant definitions, uses and tests.
2. **Breadth-first reasoning over shared evidence.** The **General Agent** checks for logic errors and unmet requirements. In the configuration shown above, the **Scenario Agent (SA)** compares behavior before and after the change while holding the caller, input and preconditions fixed.
3. **Follow-up retrieval.** If evidence is missing, each agent can request one batch of up to six parallel Git reads per group and reassess its findings.
4. **PR-level synthesis.** FlashCodeReview pools findings across groups, checks for missed issues, verifies claims against the source and merges duplicates that share a root cause and fix.

<details>
<summary><strong>Why compare the same scenario?</strong> An example from node-postgres</summary>

In [node-postgres #3547](https://github.com/brianc/node-postgres/pull/3547), setting `NODE_PG_FORCE_NATIVE` to an empty string used to select the native client. After a presence check became a truthiness check, the same configuration selected the JavaScript client. Testing only an unset variable or a nonempty value would miss this change.

In a controlled study on 151 AACR-Bench v2 PRs, the Scenario Agent found an additional confirmed issue in **23 PRs (15.2%)** after an initial general review. A second general review found one in **6 PRs (4.0%)** under the same three-comment budget per change group.

</details>

[Implementation guide](docs/architecture.md) · [General Agent prompt](review/v2/assets/general_agent.md) · [Scenario Agent prompt](review/v2/assets/scenario_agent.md)

## Results

### Across benchmarks

Across the three benchmarks, **FlashCodeReview** uses **96.9–97.1% fewer tokens per PR** than OpenCodeReview. **FlashCodeReview (w/ SA)** uses **94.7–95.4% fewer tokens** and achieves a **3.00–7.34× speedup** over the same baseline. The main experiments use DeepSeek-V4.1-Flash with thinking disabled for review and judging.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/benchmarks-dark.png">
    <img src="assets/benchmarks-light.png" width="1120" alt="Compared with OpenCodeReview on AACR-Bench v2, SWE-PRBench and LegoReview-Bench, FlashCodeReview (w/ SA) gains 2.22, 6.90 and 0.10 F1 points, uses 95.4%, 95.2% and 94.7% fewer tokens per PR, and achieves speedups of 7.34×, 6.23× and 3.00×.">
  </picture>
</p>

**FlashCodeReview** achieves the highest F1 on AACR-Bench v2. **FlashCodeReview (w/ SA)** leads on SWE-PRBench and LegoReview-Bench and outperforms Claude Code, Codex, GitHub Copilot CLI and OpenCodeReview in F1 on all three benchmarks. On SWE-PRBench, adding the Scenario Agent raises recall from 54.70% to 62.20% and F1 from 46.80% to 48.20%.

[Table 1 · Full results (CSV)](bench/results/flashcodereview-table-1.csv) · [Evaluation settings](docs/benchmarks.md#paper-results)

### Across models

On AACR-Bench v2, **FlashCodeReview (w/ SA)** improves F1 over OpenCodeReview with four of the five models and matches it with Qwen4-Max. With Qwen4-Max, both methods score **26.40% F1**, while FlashCodeReview (w/ SA) reduces mean token use from **2.64 million to 121.8 thousand per PR**.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/models-dark.png">
    <img src="assets/models-light.png" width="1120" alt="On AACR-Bench v2, FlashCodeReview (w/ SA) cuts token use relative to OpenCodeReview by 95.4% with DeepSeek-V4.1-Flash, 82.4% with Claude Sonnet 5.5, 95.4% with Qwen4-Max, 59.6% with GPT-6.3 Astra and 72.8% with Kimi K3.1 Pro.">
  </picture>
</p>

[Table 2 · Results by model (CSV)](bench/results/flashcodereview-table-2.csv)

## Reproduction

### Quick start

The CLI requires Git, Go 1.23+ and Python 3.10+. For benchmark evaluation, use Python 3.12+ on Linux or macOS.

```bash
git clone https://github.com/RISE-X-Lab/FlashCodeReview.git
cd FlashCodeReview
go build -trimpath -o bin/flashreview ./cmd/flashreview
```

Test both profiles offline with a temporary Git repository and a mock model. No API key is required.

```bash
go test ./cmd/flashreview -run '^TestFlashCodeReviewProfiles$' -v
```

### Review profiles

| Configuration | `--profile` | Agents per change group |
| --- | --- | --- |
| FlashCodeReview (w/ SA) | `fcr-sa` (default) | General Agent and Scenario Agent |
| FlashCodeReview | `fcr` | General Agent |

Set `DEEPSEEK_API_KEY` in your environment to review the latest commit with the default `deepseek-flash` model. The provider receives selected diffs, source windows and any requirements you supply.

```bash
bin/flashreview review --repo /path/to/checkout --from HEAD^ --to HEAD --profile fcr-sa
```

For a pull request, set `--from` to its base branch and `--to` to its head. The following example runs only the General Agent and reads the PR description from `pr.md`.

```bash
bin/flashreview review --repo /path/to/checkout \
  --from origin/main --to HEAD \
  --profile fcr --context-file pr.md \
  --format json > review.json
```

Set `FLASHREVIEW_PROFILE` to choose a default for the CLI and benchmark runner. For another Chat Completions provider, set `FLASHREVIEW_BASE_URL`, `FLASHREVIEW_MODEL` and `FLASHREVIEW_API_KEY`.

<details>
<summary>Reading a JSON report</summary>

The report contains anchored findings in `comments`, per-file status in `coverage` and request and token counts in `stages`. Add `--trace-evidence` to inspect the source lines reviewed. Exit code `3` means the report is partial. Check `coverage` and `warnings` before using the findings.

</details>

### Benchmark settings

The guides below cover data preparation, review and scoring. Use `--profile fcr-sa` or `--profile fcr` with `bench/run.py` and keep each run in a separate results directory.

| Benchmark | Review set | Quality evaluation | Instructions |
| --- | --- | --- | --- |
| AACR-Bench v2 | 151 PRs | File-level F1 | [Prepare, run and score](docs/evaluation.md#prepare-and-run) |
| SWE-PRBench | 100 PRs, `paper` split | 97 PRs with eligible references | [Prepare](bench/README.md#prepare-and-verify) · [Run](bench/README.md#review) · [Score](bench/README.md#score-swe-prbench) |
| LegoReview-Bench | 75 PRs, `test` split | Macro F1 over 64 PRs with defects and 11 clean PRs | [Prepare](bench/README.md#prepare-and-verify) · [Run](bench/README.md#review) · [Score](bench/README.md#score-legoreview-bench) |

The runner allows **30 minutes per PR**, **5 minutes per request** and **16,384 output tokens per request**. Review time and token usage exclude preparation and judging. The presets use the current prompts and the `deepseek-flash` model alias, so reruns can differ from the paper.

<details>
<summary>Development checks</summary>

```bash
go vet ./...
go test -race ./...
python3 -m compileall -q bench review/v2/postprocess tools
```

</details>

## Citation

If you use FlashCodeReview in your research, please cite [our paper](https://arxiv.org/abs/2612.45092).

```bibtex
@misc{he2026flashcodereviewefficientagenticcode,
  title         = {{FlashCodeReview}: Efficient Agentic Code Review with Breadth-First Reasoning},
  author        = {Xuning He and Zibin Feng and Qingyuan Shi and Anping Su and
                   Binghuan Wang and Yu Wu and Xue Jiang and Yihong Dong},
  year          = {2026},
  eprint        = {2612.45092},
  archivePrefix = {arXiv},
  primaryClass  = {cs.CL},
  url           = {https://arxiv.org/abs/2612.45092}
}
```

## Acknowledgments

FlashCodeReview uses selected file rules, prompts and source-handling code from [OpenCodeReview](https://github.com/alibaba/open-code-review). See the [attribution notice](third_party/opencodereview/NOTICE) and [third-party licenses](third_party).
