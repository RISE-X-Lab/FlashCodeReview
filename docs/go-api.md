# FlashCodeReview Go API

Import [`review/v2`](../review/v2) to review a committed Git range. Git and Python 3.10 or later must be on `PATH`. The package embeds the tokenizer, prompts, language rules and PR-level synthesis worker.

```go
package example

import (
    "context"
    "os"
    "time"

    review "github.com/RISE-X-Lab/FlashCodeReview/review/v2"
)

func reviewChanges(ctx context.Context, repo, base, head string) (*review.Report, error) {
    provider, err := review.NewOpenAICompatible(
        "https://api.deepseek.com/v1",
        "deepseek-flash",
        os.Getenv("DEEPSEEK_API_KEY"),
        5*time.Minute,
    )
    if err != nil {
        return nil, err
    }
    return review.Review(ctx, review.Request{
        Repository: repo,
        Base:       base,
        Head:       head,
    }, provider, review.Options{Profile: review.ProfileFCRSA})
}
```

## Choose a profile

| Configuration | `Options.Profile` | CLI or `FLASHREVIEW_PROFILE` |
| --- | --- | --- |
| FlashCodeReview (w/ SA) | `ProfileFCRSA` (default) | `fcr-sa` |
| FlashCodeReview | `ProfileFCR` | `fcr` |

The zero value of `Options` runs the General Agent and Scenario Agent. `ProfileFCR` runs the General Agent alone. Both configurations include follow-up retrieval and PR-level synthesis. Use `Options.Concurrency` to limit parallel work and `Options.InitialSymbolLimit` to cap initial symbol searches. A nil pointer selects six symbols. A pointer to zero retains local windows and permits follow-up reads.

`Request.TaskContext` supplies requirements or a PR description. `Request.Paths` selects exact changed paths. A nil slice uses the default file selection and an empty slice selects no files. `Request.Rules` overrides language rules for specific paths.

Implement `Provider.Chat` to replay responses in tests or integrate another model provider. The method can run concurrently. Return one choice for a successful response and include token usage when available.

## Read a report

A repository or input failure returns an error. If the review is incomplete, inspect `Report.Status`, `Report.Coverage` and `Report.Warnings` alongside the available findings. The CLI returns 0 for a complete report, 3 for a partial report, 2 for invalid arguments and 1 for an operational error.

| Go field | JSON key | Meaning |
| --- | --- | --- |
| `Report.Findings` | `comments` | Verified findings with path, side, quoted code and line range |
| `Report.Groups` | `groups` | One `ChangeGroup` per group of related files |
| `ChangeGroup.InitialSymbols` | `prefetch_symbols` | Ranked symbols selected for initial evidence |
| `ChangeGroup.InitialEvidence` | `prefetch` | Initial source window counts, token use and content digest |
| `ChangeGroup.FollowUpBatches` | `supplement_batches` | Sum of follow-up batches across the group's agents |
| `ChangeGroup.FollowUpRequests` | `requested_evidence` | Request outcomes when `RepairFollowUpRequests` is enabled |
| `Report.AdditionalReviewEvidence` | `supplemental_evidence_trace` | Evidence coordinates from the additional review when tracing is enabled |
| `Report.Stages` | `stages` | Requests, token counts and cumulative API time by stage |

Set `Options.TraceEvidence` to inspect source coordinates and `Options.IncludeCandidates` to retain the anchored pool before synthesis. The CLI equivalents are `--trace-evidence` and `--include-candidates` with `--format json`. Cumulative API time can exceed elapsed time because requests overlap.

The `profile` field records `fcr` or `fcr-sa`. The `candidate_alignment` stage records usage for matching additional findings.

[Implementation guide](architecture.md) · [CLI quick start](../README.md#quick-start) · [Benchmark setup](benchmarks.md)
