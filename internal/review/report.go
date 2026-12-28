package review

import (
	"context"
	"time"

	"github.com/RISE-X-Lab/FlashCodeReview/internal/model"
	"github.com/RISE-X-Lab/FlashCodeReview/internal/repository"
)

const (
	Complete     = "complete"
	Partial      = "partial"
	Skipped      = "skipped"
	outsideScope = "outside the requested path scope"
)

type Options struct {
	Context           string
	Paths             map[string]bool
	Concurrency       int
	SupplementBatches int
	MaxOutputTokens   int
}

type Report struct {
	SchemaVersion  int              `json:"schema_version"`
	Status         string           `json:"status"`
	Base           string           `json:"base"`
	Head           string           `json:"head"`
	MergeBase      string           `json:"merge_base"`
	Groups         []GroupReport    `json:"groups"`
	Coverage       []Coverage       `json:"coverage"`
	Comments       []Finding        `json:"comments"`
	Stages         map[string]Stage `json:"stages"`
	Warnings       []string         `json:"warnings,omitempty"`
	ElapsedSeconds float64          `json:"elapsed_seconds"`
}

type GroupReport struct {
	ID                int      `json:"id"`
	Focus             string   `json:"focus"`
	Files             []string `json:"files"`
	PrefetchSymbols   []string `json:"prefetch_symbols"`
	SupplementBatches int      `json:"supplement_batches"`
	ProposedComments  int      `json:"proposed_comments"`
	AnchoredComments  int      `json:"anchored_comments"`
}

type Coverage struct {
	Path   string `json:"path"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type Finding struct {
	Path      string          `json:"path"`
	Side      repository.Side `json:"side"`
	StartLine lineHint        `json:"start_line"`
	EndLine   int             `json:"end_line"`
	Quote     string          `json:"quote"`
	Content   string          `json:"content"`
}

type Stage struct {
	Requests             int   `json:"requests"`
	RequestsWithoutUsage int   `json:"requests_without_usage"`
	InputTokens          int64 `json:"input_tokens"`
	OutputTokens         int64 `json:"output_tokens"`
	APIMilliseconds      int64 `json:"api_milliseconds"`
}

type stageStats map[string]Stage

func (stats stageStats) accumulate(name string, step Stage) {
	total := stats[name]
	total.Requests += step.Requests
	total.RequestsWithoutUsage += step.RequestsWithoutUsage
	total.InputTokens += step.InputTokens
	total.OutputTokens += step.OutputTokens
	total.APIMilliseconds += step.APIMilliseconds
	stats[name] = total
}

func (stats stageStats) request(ctx context.Context, provider model.Provider, stage, instructions, prompt string, maxOutput int, additions ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	begin := time.Now()
	resp, err := provider.Complete(ctx, instructions, append([]string{prompt}, additions...), maxOutput)
	step := Stage{Requests: 1, APIMilliseconds: time.Since(begin).Milliseconds()}
	if resp.Usage != nil {
		step.InputTokens, step.OutputTokens = resp.Usage.Input, resp.Usage.Output
	} else {
		step.RequestsWithoutUsage = 1
	}
	stats.accumulate(stage, step)
	return resp.Text, err
}
