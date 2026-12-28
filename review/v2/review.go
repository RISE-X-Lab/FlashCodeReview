// Package v2 implements FlashCodeReview. With the Scenario Agent enabled,
// both agents reason in parallel over shared initial evidence. PR-level
// synthesis verifies and consolidates their findings into one report.
package v2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/RISE-X-Lab/FlashCodeReview/internal/model"
	"github.com/RISE-X-Lab/FlashCodeReview/internal/repository"
)

const (
	Complete = "complete"
	Partial  = "partial"
	Skipped  = "skipped"

	defaultContextTokens  = 200_000
	defaultOutputTokens   = 16_384
	defaultConcurrency    = 8
	defaultGitConcurrency = 16
)

// Provider completes one model request. A reviewer may call it
// concurrently. Return ChoiceCount=1 for a normal reply and include usage, if
// available, even when an error occurred.
type Provider interface {
	Chat(context.Context, ChatRequest) (ChatResponse, error)
}

type (
	ChatRequest  = model.ChatRequest
	ChatResponse = model.ChatResponse
	Message      = model.Message
	Tool         = model.Tool
	Function     = model.Function
	ToolCall     = model.ToolCall
	Usage        = model.Usage
)

// NewOpenAICompatible constructs the supplied Chat Completions transport.
// baseURL is the API base directory, for example https://api.deepseek.com/v1.
func NewOpenAICompatible(baseURL, modelName, key string, timeout time.Duration) (Provider, error) {
	return model.New(baseURL, modelName, key, timeout)
}

// Profile selects the agents that review each change group. Both profiles use PR-level synthesis.
type Profile string

const (
	// ProfileFCR runs FlashCodeReview with the General Agent.
	ProfileFCR Profile = "fcr"
	// ProfileFCRSA runs FlashCodeReview (w/ SA) with both agents by default.
	ProfileFCRSA Profile = "fcr-sa"

	// Deprecated: use ProfileFCR.
	ProfileOnlyGA = ProfileFCR
	// Deprecated: use ProfileFCRSA.
	ProfileFlashCodeReview = ProfileFCRSA
)

// ParseProfile resolves CLI and API inputs to the profile stored in new reports.
func ParseProfile(name string) (Profile, error) {
	switch Profile(name) {
	case "", ProfileFCRSA, "flashcodereview":
		return ProfileFCRSA, nil
	case ProfileFCR, "only-GA":
		return ProfileFCR, nil
	default:
		return "", fmt.Errorf("unknown FlashCodeReview profile %q (use %s or %s)", name, ProfileFCR, ProfileFCRSA)
	}
}

// Options controls execution. The zero value runs FlashCodeReview with both agents.
type Options struct {
	ContextTokens   int
	MaxOutputTokens int
	Concurrency     int
	Profile         Profile
	// IncludeCandidates records the anchored candidate findings before PR-level synthesis.
	IncludeCandidates bool
	// SkipGroupVerification applies to candidate-only runs. Review verifies findings in both profiles.
	SkipGroupVerification bool
	// InitialSymbolLimit caps symbol searches for initial evidence. Nil uses six. Zero keeps only local windows.
	InitialSymbolLimit      *int
	RepairFollowUpRequests  bool
	PrioritizeCalledSymbols bool
	// AgentThinking enables thinking for agent reviews and reassessments.
	AgentThinking    bool
	CompactEvidence  bool
	LargeGroupsFirst bool
	TraceEvidence    bool
}

// Request names two revisions in a local Git object store. Review compares
// their merge base with Head and does not check out either revision.
type Request struct {
	Repository  string
	Base, Head  string
	TaskContext string
	// Paths limits review to these exact changed paths. Nil uses the default
	// selection, and an empty non-nil slice selects nothing.
	Paths []string
	// Rules supplies explicit text for exact file paths. Empty text opts out
	// of the built-in rules for that path.
	Rules map[string]string
}

type Side string

const (
	Old Side = "old"
	New Side = "new"
)

// Finding describes an issue anchored to a line range in a Git snapshot.
type Finding struct {
	Path      string `json:"path"`
	Side      Side   `json:"side"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Quote     string `json:"quote"`
	Content   string `json:"content"`
	Category  string `json:"category,omitempty"`
	Severity  string `json:"severity,omitempty"`
}

type Coverage struct {
	Path   string `json:"path"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// ChangeGroup records the files, evidence and findings for a group. The JSON
// names prefetch and supplement_batches denote initial evidence and the total
// number of follow-up batches across both agents, respectively.
type ChangeGroup struct {
	ID                  int                    `json:"id"`
	Focus               string                 `json:"focus"`
	Files               []string               `json:"files"`
	InitialSymbols      []string               `json:"prefetch_symbols"`
	InitialEvidence     *InitialEvidenceTrace  `json:"prefetch,omitempty"`
	FollowUpRequests    []FollowUpRequestTrace `json:"requested_evidence,omitempty"`
	FollowUpBatches     int                    `json:"supplement_batches"`
	ProposedFindings    int                    `json:"proposed_comments"`
	AnchoredFindings    int                    `json:"anchored_comments"`
	FilteredFindings    int                    `json:"filtered_comments"`
	EvidenceTrace       []EvidenceTrace        `json:"evidence_trace,omitempty"`
	EvidenceTokensSaved int                    `json:"evidence_tokens_saved,omitempty"`
}

type Stage struct {
	Requests             int   `json:"requests"`
	RequestsWithoutUsage int   `json:"requests_without_usage"`
	InputTokens          int64 `json:"input_tokens"`
	OutputTokens         int64 `json:"output_tokens"`
	APIMilliseconds      int64 `json:"api_milliseconds"`
}

// Report combines PR-level findings, file coverage and per-stage usage.
type Report struct {
	SchemaVersion            int                     `json:"schema_version"`
	Status                   string                  `json:"status"`
	Base                     string                  `json:"base"`
	Head                     string                  `json:"head"`
	MergeBase                string                  `json:"merge_base"`
	Groups                   []ChangeGroup           `json:"groups"`
	Coverage                 []Coverage              `json:"coverage"`
	Findings                 []Finding               `json:"comments"`
	Stages                   map[string]Stage        `json:"stages"`
	Warnings                 []string                `json:"warnings,omitempty"`
	ElapsedSeconds           float64                 `json:"elapsed_seconds"`
	Profile                  Profile                 `json:"profile,omitempty"`
	Selection                *SelectionSummary       `json:"selection,omitempty"`
	AdditionalReviewEvidence []AdditionalReviewTrace `json:"supplemental_evidence_trace,omitempty"`
}

type reviewRun struct {
	repo                 *repository.Snapshot
	provider             Provider
	options              Options
	promptLimit          int
	initialSymbolLimit   int
	initialEvidenceCache sync.Map
}

type groupResult struct {
	group    ChangeGroup
	checked  map[string]bool
	findings []Finding
	metrics  map[string]Stage
	warnings []string
	reason   string
}

// Review returns a report for the requested Git revisions. Input and snapshot
// failures return errors. Review-stage failures retain available findings and
// identify incomplete paths in the report.
func Review(ctx context.Context, input Request, provider Provider, options Options) (*Report, error) {
	return review(ctx, input, provider, options, true)
}

func review(ctx context.Context, input Request, provider Provider, options Options, withSynthesis bool) (*Report, error) {
	started := time.Now()
	if provider == nil {
		return nil, errors.New("model provider is required")
	}
	if options.ContextTokens == 0 {
		options.ContextTokens = defaultContextTokens
	}
	if options.MaxOutputTokens == 0 {
		options.MaxOutputTokens = defaultOutputTokens
	}
	if options.Concurrency == 0 {
		options.Concurrency = defaultConcurrency
	}
	if options.ContextTokens < 1 || options.MaxOutputTokens < 1 || options.Concurrency < 1 {
		return nil, errors.New("token limits and concurrency must be positive")
	}
	profile, err := ParseProfile(string(options.Profile))
	if err != nil {
		return nil, err
	}
	options.Profile = profile
	if withSynthesis {
		options.LargeGroupsFirst = true
		options.SkipGroupVerification = false
	}
	symbolLimit := DefaultInitialSymbolLimit
	if options.InitialSymbolLimit != nil {
		symbolLimit = *options.InitialSymbolLimit
	}
	if symbolLimit < 0 || symbolLimit > MaxInitialSymbolLimit {
		return nil, fmt.Errorf("initial evidence symbol limit must be between 0 and %d", MaxInitialSymbolLimit)
	}
	if input.Head == "" {
		input.Head = "HEAD"
	}
	repo, err := repository.OpenLimited(ctx, input.Repository, input.Base, input.Head, defaultGitConcurrency)
	if err != nil {
		return nil, err
	}
	files, err := repo.Files(ctx)
	if err != nil {
		return nil, err
	}
	report := &Report{
		SchemaVersion: 1, Status: Complete, Base: repo.Base, Head: repo.Head, MergeBase: repo.MergeBase,
		Groups: []ChangeGroup{}, Findings: []Finding{}, Coverage: make([]Coverage, 0, len(files)), Stages: make(map[string]Stage), Profile: options.Profile,
	}
	run := reviewRun{repo: repo, provider: provider, options: options,
		promptLimit: int(0.8 * float64(options.ContextTokens)), initialSymbolLimit: symbolLimit}
	selected, allChanges := run.selectChanges(ctx, files, input.Paths, report)
	var python string
	if withSynthesis && len(selected) > 0 {
		python, err = prepareSynthesisWorker(ctx)
		if err != nil {
			return nil, err
		}
	}
	groups := run.groupChanges(ctx, selected, report)
	results := run.reviewChangeGroups(ctx, groups, allChanges, input)
	for _, group := range results {
		report.Groups = append(report.Groups, group.group)
		report.Findings = append(report.Findings, group.findings...)
		report.Warnings = append(report.Warnings, group.warnings...)
		for name, stage := range group.metrics {
			accumulate(report.Stages, name, stage)
		}
	}
	byPath := make(map[string]int, len(selected))
	for i, group := range groups {
		for _, file := range group.Diffs {
			byPath[file.path] = i
		}
	}
	for i, coverage := range report.Coverage {
		if group, ok := byPath[coverage.Path]; ok {
			switch result := results[group]; {
			case result.checked[coverage.Path]:
				report.Coverage[i].Status = Complete
			default:
				report.Coverage[i].Reason = result.reason
				report.Status = Partial
			}
		}
	}
	report.ElapsedSeconds = time.Since(started).Seconds()
	if options.IncludeCandidates {
		report.Selection = &SelectionSummary{PrimaryCandidates: len(report.Findings), DiscoveryGroups: []int{},
			Candidates: append([]Finding(nil), report.Findings...)}
	}
	if python != "" && ctx.Err() == nil {
		final, err := run.synthesizePR(ctx, python, input.TaskContext, report)
		if err != nil {
			report.Status = Partial
			report.Warnings = append(report.Warnings, fmt.Sprintf("PR-level synthesis failed: %v. Initial findings retained.", err))
		} else {
			report.Findings = final.Findings
			report.Stages = final.Stages
			report.Warnings = final.Warnings
			report.AdditionalReviewEvidence = final.AdditionalReviewEvidence
		}
		report.ElapsedSeconds = time.Since(started).Seconds()
	} else if python != "" {
		report.Status = Partial
		report.Warnings = append(report.Warnings, "Review canceled before PR-level synthesis. Initial findings retained.")
	}
	return report, nil
}

func (r *reviewRun) reviewChangeGroups(ctx context.Context, groups []changeGroup, allChanges []change, input Request) []groupResult {
	results := make([]groupResult, len(groups))
	order := make([]int, len(groups))
	for i := range order {
		order[i] = i
	}
	if r.options.LargeGroupsFirst {
		weights := make([]int, len(groups))
		for i, group := range groups {
			for _, file := range group.Diffs {
				weights[i] += file.tokens
			}
		}
		slices.SortStableFunc(order, func(a, b int) int { return weights[b] - weights[a] })
	}
	if r.options.Profile == ProfileFCRSA && r.options.Concurrency > 1 {
		// Each job writes one slot. Pool the two agents in a stable order
		// after all jobs finish, even if the Scenario Agent finishes first.
		byAgent := make([][2]groupResult, len(groups))
		reviewJobs(2*len(groups), r.options.Concurrency, func(job int) {
			groupIndex := order[job/2]
			agent := reviewAgent(job % 2)
			byAgent[groupIndex][agent] = r.runAgent(ctx, groupIndex+1, groups[groupIndex], allChanges, input, agent)
		})
		for i, findings := range byAgent {
			results[i] = poolAgentFindings(findings[generalAgent], findings[scenarioAgent])
		}
		return results
	}
	workers := min(len(groups), r.options.Concurrency)
	if len(groups) <= 2 || workers <= 1 {
		for i, group := range groups {
			results[i] = r.reviewGroup(ctx, i+1, group, allChanges, input)
		}
		return results
	}
	reviewJobs(len(groups), workers, func(i int) {
		i = order[i]
		results[i] = r.reviewGroup(ctx, i+1, groups[i], allChanges, input)
	})
	return results
}

func reviewJobs(total, limit int, run func(int)) {
	jobs := make(chan int)
	var wait sync.WaitGroup
	for range min(total, limit) {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for i := range jobs {
				run(i)
			}
		}()
	}
	for i := range total {
		jobs <- i
	}
	close(jobs)
	wait.Wait()
}

func (r *reviewRun) ask(ctx context.Context, metrics map[string]Stage, stage string, messages []Message, jsonMode bool, tools []Tool) (ChatResponse, error) {
	if err := ctx.Err(); err != nil {
		return ChatResponse{}, err
	}
	started := time.Now()
	request := ChatRequest{
		Messages: messages, MaxOutputTokens: r.options.MaxOutputTokens,
		JSON: jsonMode, Tools: tools, UseCompletionLimit: true,
		Thinking: r.options.AgentThinking && (stage == "evidence_initial" || stage == "evidence_final"),
	}
	temperature := 0.0
	request.Temperature = &temperature
	reply, err := r.provider.Chat(ctx, request)
	step := Stage{Requests: 1, APIMilliseconds: time.Since(started).Milliseconds()}
	if reply.Usage == nil || reply.Usage.Input < 0 || reply.Usage.Output < 0 {
		step.RequestsWithoutUsage = 1
	} else {
		step.InputTokens, step.OutputTokens = reply.Usage.Input, reply.Usage.Output
	}
	accumulate(metrics, stage, step)
	if err == nil && (reply.ChoiceCount != 1 || reply.FinishReason == "content_filter") {
		err = fmt.Errorf("%s did not return one available choice", stage)
	}
	return reply, err
}

func accumulate(stages map[string]Stage, name string, step Stage) {
	stage := stages[name]
	stage.Requests += step.Requests
	stage.RequestsWithoutUsage += step.RequestsWithoutUsage
	stage.InputTokens += step.InputTokens
	stage.OutputTokens += step.OutputTokens
	stage.APIMilliseconds += step.APIMilliseconds
	stages[name] = stage
}
