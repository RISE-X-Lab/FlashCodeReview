# FlashCodeReview implementation

[`Review`](../review/v2/review.go) takes a local repository, two revisions and a model provider. The old snapshot is the Git merge base. The new snapshot is the PR head. The engine reads both through Git without switching branches.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="../assets/flashcodereview-method-dark.png">
    <img src="../assets/flashcodereview-method.png" width="1120" alt="FlashCodeReview (w/ SA) from file grouping through PR-level synthesis">
  </picture>
</p>

## File grouping and initial evidence

[File selection](../review/v2/changes.go) applies the path scope, repository rules, file types and diff budget. Deleted paths contribute metadata. Eligible submodule changes appear as pointer diffs. The report records skipped files and the reasons for skipping them.

[File grouping](../review/v2/grouping.go) gives each selected file exactly one change group. Two or three files share a group if the total churn is below 200 lines. Otherwise those files are reviewed separately. For four or more files, the model proposes groups from path, status and line counts. The engine ignores duplicate assignments, gives unassigned files their own groups and splits groups above ten files or the diff budget. If grouping fails, it reviews files separately.

[Initial evidence](../review/v2/evidence.go) combines the group diff with two kinds of source windows.

- **Local windows** include the lines around each edit at the PR head. A Python window can expand to the enclosing function.
- **Symbol windows** come from definitions, uses and tests of up to six symbols ranked from the added and deleted lines. A dependency can live in an unchanged file or another group.

Overlapping windows merge within the same path and snapshot. The window budget is the smaller of 3,500 tokens and two thirds of the prompt space remaining after instructions, the group prompt and a 400-token reserve. The [cache](../review/v2/initial_evidence.go) keys initial evidence by group and budget. Agents with matching budgets reuse the same source windows.

## Parallel reasoning and follow-up retrieval

The [General Agent](../review/v2/assets/general_agent.md) and [Scenario Agent](../review/v2/assets/scenario_agent.md) use the same [response format](../review/v2/assets/agent_response.md) and [review loop](../review/v2/agents.go). The General Agent checks implementation logic and requirements. The Scenario Agent holds the caller, input and preconditions fixed and checks whether a constraint that held at the merge base still holds at the PR head. FlashCodeReview (`fcr`) runs the General Agent alone. FlashCodeReview (w/ SA) (`fcr-sa`) runs both agents on the same change group.

Each agent owns a copy of the window list. If evidence is missing, the agent can request **one batch of up to six Git reads per group** by path and line or by symbol. The [resolver](../review/v2/evidence.go) removes duplicate requests, executes reads in parallel and merges the windows in request order. Unused initial tokens carry over, with up to 2,000 more tokens subject to the prompt limit. The agent sees unavailable reads when it reassesses the change. A failed reassessment preserves initial findings and records a warning.

[Anchoring](../review/v2/anchor.go) matches a quoted snippet on an assigned path against the new and old sides of the diff, then the PR-head file. [Group verification](../review/v2/filter.go) checks candidates against the diff. Results are pooled in stable group and agent order regardless of completion time.

## PR-level synthesis

Both configurations call [`synthesizePR`](../review/v2/pr_synthesis.go). The Go process owns Git access, model calls, credentials, cancellation and concurrency limits. The embedded [Python worker](../review/v2/postprocess/main.py) uses those interfaces through stdin and stdout.

1. Pool anchored agent findings and identify duplicate claims. A [gap review](../review/v2/postprocess/gap_review.py) checks selected hunks for missed issues while related findings are consolidated.
2. The [context review](../review/v2/postprocess/context_review.py) looks beyond the hunks for additional candidates. Verify these against the retrieved evidence and align them with the existing findings.
3. [Check the remaining claims](../review/v2/postprocess/qualification.py) and [consolidate duplicates](../review/v2/postprocess/consolidation.py) that share a root cause and require the same fix. Preserve file and line anchors in the final report.

The default limits are eight concurrent agent reviews, sixteen Git operations, a 200,000-token context window, an 80% prompt limit and 16,384 completion tokens. Larger diffs take priority in the parallel queue.

See the [Go API](go-api.md) for configuration and report fields, the [CLI](../cmd/flashreview) for command-line options and the [benchmark guide](benchmarks.md) for evaluation.
