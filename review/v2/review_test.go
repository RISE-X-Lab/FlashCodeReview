package v2_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v2 "github.com/RISE-X-Lab/FlashCodeReview/review/v2"
)

type providerFunc func(context.Context, v2.ChatRequest) (v2.ChatResponse, error)

func (f providerFunc) Chat(ctx context.Context, request v2.ChatRequest) (v2.ChatResponse, error) {
	return f(ctx, request)
}

func answer(text string) v2.ChatResponse {
	return v2.ChatResponse{Text: text, ChoiceCount: 1, FinishReason: "stop", Usage: &v2.Usage{Input: 20, Output: 5}}
}

func TestParallelAgentsPreserveFindingsAndReportOrder(t *testing.T) {
	req := fixture(t)
	req.Paths = []string{"main.py"}
	reply := func(call v2.ChatRequest) v2.ChatResponse {
		finding := "General finding"
		if strings.Contains(call.Messages[0].Content, "Scenario Agent") {
			finding = "Scenario finding"
		}
		return answer(`{"checked_files":["main.py"],"comments":[{"path":"main.py","existing_code":"return calculate(value) + 1","content":"` +
			finding + `"}],"needed_evidence":[]}`)
	}
	opts := v2.Options{Concurrency: 1, Profile: v2.ProfileFCRSA, SkipGroupVerification: true}
	serial, err := v2.ReviewCandidates(context.Background(), req, providerFunc(func(_ context.Context, call v2.ChatRequest) (v2.ChatResponse, error) {
		return reply(call), nil
	}), opts)
	if err != nil {
		t.Fatal(err)
	}

	opts.Concurrency = 2
	arrived := make(chan struct{})
	var calls atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	parallel, err := v2.ReviewCandidates(ctx, req, providerFunc(func(ctx context.Context, call v2.ChatRequest) (v2.ChatResponse, error) {
		if calls.Add(1) == 2 {
			close(arrived)
		}
		select {
		case <-arrived:
			return reply(call), nil
		case <-ctx.Done():
			return v2.ChatResponse{}, ctx.Err()
		}
	}), opts)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || parallel.Status != v2.Complete || len(parallel.Findings) != 2 ||
		!reflect.DeepEqual(serial.Findings, parallel.Findings) ||
		!reflect.DeepEqual(serial.Coverage, parallel.Coverage) ||
		!reflect.DeepEqual(serial.Groups, parallel.Groups) {
		t.Fatalf("parallel review changed results: serial=%+v parallel=%+v", serial, parallel)
	}
}

func TestLargestFirstPreservesChangeGroupOwnership(t *testing.T) {
	req := fixture(t)
	if err := os.WriteFile(filepath.Join(req.Repository, "z_large.py"),
		[]byte(strings.Repeat("setting = True\n", 220)), 0o600); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", req.Repository}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("add", "z_large.py")
	git("commit", "-qm", "large change")
	req.Head = git("rev-parse", "HEAD")
	var first atomic.Bool
	var largeFirst atomic.Bool
	provider := providerFunc(func(_ context.Context, call v2.ChatRequest) (v2.ChatResponse, error) {
		header, _, _ := strings.Cut(call.Messages[1].Content, "\n")
		_, filesJSON, _ := strings.Cut(header, ": ")
		var files []string
		if err := json.Unmarshal([]byte(filesJSON), &files); err != nil {
			return v2.ChatResponse{}, err
		}
		if first.CompareAndSwap(false, true) {
			largeFirst.Store(len(files) == 1 && files[0] == "z_large.py")
		}
		payload, err := json.Marshal(map[string]any{
			"checked_files": files, "comments": []any{}, "needed_evidence": []any{},
		})
		return answer(string(payload)), err
	})
	report, err := v2.ReviewCandidates(context.Background(), req, provider, v2.Options{
		Concurrency: 2, Profile: v2.ProfileFCRSA, LargeGroupsFirst: true, SkipGroupVerification: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !largeFirst.Load() || report.Status != v2.Complete || len(report.Groups) != 3 {
		t.Fatalf("largest-first scheduling changed ownership: %+v", report)
	}
	for i, path := range []string{"contract.py", "main.py", "z_large.py"} {
		group := report.Groups[i]
		if group.ID != i+1 || !reflect.DeepEqual(group.Files, []string{path}) || report.Coverage[i].Status != v2.Complete {
			t.Fatalf("group %d should cover %s: %+v", i+1, path, report)
		}
	}
}

func TestInitialEvidenceFollowUpAndVerification(t *testing.T) {
	req := fixture(t)
	req.Paths = []string{"main.py"}
	req.TaskContext = "Return exactly the calculated value."
	calls := 0
	provider := providerFunc(func(_ context.Context, call v2.ChatRequest) (v2.ChatResponse, error) {
		calls++
		if call.MaxOutputTokens != 16384 {
			t.Fatalf("output limit = %d", call.MaxOutputTokens)
		}
		switch calls {
		case 1:
			if len(call.Tools) != 0 || !call.JSON || len(call.Messages) != 3 ||
				!strings.Contains(call.Messages[1].Content, req.TaskContext) {
				t.Fatal("first review format or task context changed")
			}
			evidence := call.Messages[2].Content
			if !strings.Contains(evidence, "File: impl.py (new, lines 1-3)") ||
				!strings.Contains(evidence, "File: test_math.py (new, lines 1-3)") ||
				strings.Contains(evidence, "contract.py") {
				t.Fatalf("unexpected first evidence:\n%s", evidence)
			}
			return answer(`{"checked_files":[],"comments":[],"needed_evidence":[{"path":"contract.py","side":"old","line":1},{"path":"../private.py","line":1}]}`), nil
		case 2:
			evidence := call.Messages[2].Content
			if !strings.Contains(evidence, "RETURN_CONTRACT = 'baseline'") ||
				strings.Contains(evidence, "RETURN_CONTRACT = 'next'") ||
				!strings.Contains(evidence, "Requested material unavailable") ||
				!strings.Contains(evidence, "Final round.") {
				t.Fatalf("unexpected follow-up evidence:\n%s", evidence)
			}
			return answer(`{"checked_files":["main.py"],"comments":[{"path":"main.py","existing_code":"return calculate(value) + 1","content":"The increment violates the contract.","category":"bug","severity":"medium"}],"needed_evidence":[]}`), nil
		case 3:
			if len(call.Tools) != 2 || call.JSON || !strings.Contains(call.Messages[1].Content, "\"id\":\"c-0\"") {
				t.Fatal("filter did not receive the anchored finding")
			}
			reply := answer("")
			reply.FinishReason = "tool_calls"
			var verdict v2.ToolCall
			verdict.Function.Name = "approve_all_comments"
			verdict.Function.Arguments = "{}"
			reply.ToolCalls = []v2.ToolCall{verdict}
			return reply, nil
		default:
			t.Fatalf("unexpected request %d", calls)
			return v2.ChatResponse{}, nil
		}
	})
	report, err := v2.ReviewCandidates(context.Background(), req, provider, v2.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != v2.Complete || len(report.Findings) != 1 || calls != 3 {
		t.Fatalf("unexpected review: %+v", report)
	}
	finding := report.Findings[0]
	if finding.Path != "main.py" || finding.Side != v2.New || finding.StartLine != 2 || finding.EndLine != 2 ||
		finding.Category != "bug" || finding.Severity != "medium" {
		t.Fatalf("unexpected anchor: %+v", finding)
	}
	group := report.Groups[0]
	if group.FollowUpBatches != 1 || len(group.InitialSymbols) != 1 || group.InitialSymbols[0] != "calculate" {
		t.Fatalf("unexpected evidence metrics: %+v", group)
	}
	for _, stage := range []string{"evidence_initial", "evidence_final", "review_filter"} {
		if report.Stages[stage].Requests != 1 || report.Stages[stage].InputTokens != 20 {
			t.Fatalf("unexpected %s usage: %+v", stage, report.Stages)
		}
	}
}

func TestReviewBoundedFailure(t *testing.T) {
	req := fixture(t)
	req.Paths = []string{"main.py"}
	scenarios := []struct {
		name, first, second, status string
		retryError                  bool
		wantFinding, batches        int
	}{
		{"malformed", "truncated", `{"checked_files":["main.py"],"comments":[],"needed_evidence":[]}`, v2.Complete, false, 0, 0},
		{"pending", `{"checked_files":["main.py"],"comments":[],"needed_evidence":[{"symbol":"missing"}]}`,
			`{"checked_files":["main.py"],"comments":[],"needed_evidence":[{"symbol":"missing"}]}`, v2.Partial, false, 0, 1},
		{"follow-up failure", `{"checked_files":["main.py"],"comments":[{"path":"main.py","existing_code":"return calculate(value)","content":"Check the existing behavior."}],"needed_evidence":[{"path":"contract.py"}]}`,
			"", v2.Partial, true, 1, 1},
	}
	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			fake := providerFunc(func(_ context.Context, req v2.ChatRequest) (v2.ChatResponse, error) {
				calls++
				switch calls {
				case 1:
					return answer(tc.first), nil
				case 2:
					if tc.name == "malformed" && !strings.Contains(req.Messages[2].Content, "Previous response format error") {
						t.Fatal("format retry omitted the feedback")
					}
					if tc.retryError {
						return v2.ChatResponse{}, errors.New("fixture API unavailable")
					}
					return answer(tc.second), nil
				default:
					t.Fatal("budget allowed more than two review rounds")
					return v2.ChatResponse{}, nil
				}
			})
			report, err := v2.ReviewCandidates(context.Background(), req, fake, v2.Options{SkipGroupVerification: true})
			if err != nil {
				t.Fatal(err)
			}
			if report.Status != tc.status || len(report.Findings) != tc.wantFinding || calls != 2 ||
				report.Groups[0].FollowUpBatches != tc.batches {
				t.Fatalf("unexpected review: %+v", report)
			}
			if tc.retryError && report.Findings[0].Side != v2.Old {
				t.Fatalf("deleted line must be reported as old side: %+v", report.Findings)
			}
		})
	}
}

func fixture(t *testing.T) v2.Request {
	t.Helper()
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, path), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.invalid")
	write("main.py", "def run(value):\n    return calculate(value)\n")
	write("impl.py", "def calculate(value):\n    return value * 2\n")
	write("test_math.py", "def test_calculate():\n    assert calculate(2) == 4\n")
	write("contract.py", "RETURN_CONTRACT = 'baseline'\n")
	git("add", ".")
	git("commit", "-qm", "base")
	base := git("rev-parse", "HEAD")
	write("main.py", "def run(value):\n    return calculate(value) + 1\n")
	write("contract.py", "RETURN_CONTRACT = 'next'\n")
	git("add", ".")
	git("commit", "-qm", "head")
	return v2.Request{Repository: repo, Base: base, Head: git("rev-parse", "HEAD")}
}

func TestReviewGitlinkAsPointerDiff(t *testing.T) {
	req := fixture(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", req.Repository}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("update-index", "--add", "--cacheinfo", "160000,"+req.Head+",dependency")
	git("commit", "-qm", "add dependency")
	req.Head, req.Paths = "HEAD", []string{"dependency"}
	fake := providerFunc(func(_ context.Context, call v2.ChatRequest) (v2.ChatResponse, error) {
		if !strings.Contains(call.Messages[1].Content, "+Subproject commit ") {
			t.Fatal("gitlink should be represented as a pointer change")
		}
		if strings.Contains(call.Messages[2].Content, "File: dependency") {
			t.Fatal("gitlink should not be loaded as text source")
		}
		return answer(`{"checked_files":["dependency"],"comments":[],"needed_evidence":[]}`), nil
	})
	report, err := v2.ReviewCandidates(context.Background(), req, fake, v2.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != v2.Complete || len(report.Groups) != 1 || report.Groups[0].Files[0] != "dependency" {
		t.Fatalf("unexpected gitlink report: %+v", report)
	}
}
