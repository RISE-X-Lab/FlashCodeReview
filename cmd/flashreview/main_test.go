package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/RISE-X-Lab/FlashCodeReview/internal/review"
	v2 "github.com/RISE-X-Lab/FlashCodeReview/review/v2"
)

func TestReviewCommand(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	git(t, repo, "config", "user.name", "FlashCodeReview Test")
	git(t, repo, "config", "user.email", "test@example.invalid")
	writeFile(t, repo, "service.py", "def run(value):\n    return clamp_value(value)\n")
	writeFile(t, repo, "limits.py", "def clamp_value(value):\n    return min(value, 10)\n")
	writeFile(t, repo, "contract.py", "MAXIMUM = 10\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "initial")
	base := git(t, repo, "rev-parse", "HEAD")
	writeFile(t, repo, "service.py", "def run(value):\n    return clamp_value(value) + 1\n")
	writeFile(t, repo, "contract.py", "MAXIMUM = 11\n")
	git(t, repo, "commit", "-qam", "change behavior")
	writeFile(t, repo, "contract.py", "WORKTREE_ONLY = True\n")
	scope := filepath.Join(t.TempDir(), "scope.json")
	if err := os.WriteFile(scope, []byte(`["service.py"]`), 0600); err != nil {
		t.Fatal(err)
	}

	var requests atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model          string                     `json:"model"`
			Messages       []struct{ Content string } `json:"messages"`
			ResponseFormat map[string]string          `json:"response_format"`
		}
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&request) != nil ||
			request.Model != "fixture" || len(request.Messages) < 2 || len(request.Messages) > 3 || request.ResponseFormat["type"] != "json_object" {
			t.Error("unexpected model request")
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var parts []string
		for _, msg := range request.Messages[1:] {
			parts = append(parts, msg.Content)
		}
		source := strings.Join(parts, "\n")
		if strings.Contains(source, "WORKTREE_ONLY") {
			t.Error("read from the working tree")
		}
		var answer string
		switch requests.Add(1) {
		case 1:
			if !strings.Contains(source, "def clamp_value(value):") {
				t.Error("cross-file definition was not prefetched")
			}
			answer = `{"checked_files":[],"comments":[],"needed_evidence":[{"path":"contract.py","line":1,"side":"old"}]}`
		case 2:
			if !strings.Contains(source, "MAXIMUM = 10") || strings.Contains(source, "MAXIMUM = 11") {
				t.Error("old-side supplement did not read the merge-base snapshot")
			}
			answer = `{"checked_files":["service.py"],"comments":[{"path":"service.py","start_line":"12","existing_code":"def run(value):\nreturn clamp_value(value) + 1","content":"The increment exceeds the clamped maximum."}]}`
		default:
			t.Error("unexpected additional model request")
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": answer}}},
			"usage":   map[string]int{"prompt_tokens": 11, "completion_tokens": 5},
		}); err != nil {
			t.Error(err)
		}
	}))
	defer api.Close()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"review", "--method", "legacy", "--repo", repo, "--from", base,
		"--base-url", api.URL + "/v1", "--model", "fixture", "--scope-file", scope, "--format", "json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, stderr.String(), stdout.String())
	}
	var report review.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Status != "complete" || len(report.Comments) != 1 || report.Comments[0].StartLine != 1 ||
		report.Comments[0].EndLine != 2 || report.Stages["supplement"].InputTokens != 11 || requests.Load() != 2 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(report.Coverage) != 2 || report.Coverage[0].Status != "skipped" || report.Coverage[1].Status != "complete" {
		t.Fatalf("unexpected coverage: %+v", report.Coverage)
	}
}

func git(t *testing.T, repo string, arguments ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, arguments...)...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", arguments, err, output)
	}
	return strings.TrimSpace(string(output))
}

func writeFile(t *testing.T, repo, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(data), 0600); err != nil {
		t.Fatal(fmt.Errorf("write %s: %w", name, err))
	}
}

func TestFlashCodeReviewProfiles(t *testing.T) {
	t.Setenv("FLASHREVIEW_PROFILE", "")
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	git(t, repo, "config", "user.name", "FlashCodeReview Test")
	git(t, repo, "config", "user.email", "test@example.invalid")
	writeFile(t, repo, "service.py", "LIMIT = 10\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "initial")
	base := git(t, repo, "rev-parse", "HEAD")
	writeFile(t, repo, "service.py", "LIMIT = 11\n")
	git(t, repo, "commit", "-qam", "change limit")

	var scenarioAgentCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages            []v2.Message `json:"messages"`
			MaxCompletionTokens int          `json:"max_completion_tokens"`
			Temperature         *float64     `json:"temperature"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "invalid model request", http.StatusBadRequest)
			return
		}
		var answer string
		prompt := request.Messages[0].Content
		switch {
		case len(request.Messages) == 3 && request.MaxCompletionTokens == 16384 &&
			(strings.HasPrefix(prompt, "You are the General Agent") || strings.HasPrefix(prompt, "You are the Scenario Agent")):
			if strings.Contains(prompt, "Scenario Agent") {
				scenarioAgentCalls.Add(1)
			}
			answer = `{"checked_files":["service.py"],"comments":[],"needed_evidence":[]}`
		case strings.HasPrefix(prompt, "Review these changed code regions") &&
			strings.Contains(request.Messages[1].Content, "LIMIT = 11"):
			answer = `{"findings":[{"region":0,"line":1,"quote":"LIMIT = 11","comment":"The increased limit permits an unsupported value."}]}`
		case strings.HasPrefix(prompt, "Independently check proposed"):
			answer = `{"keep":[0]}`
		case strings.HasPrefix(prompt, "You are finalizing"):
			answer = `{"reject":[],"advisory":[],"unproven":[],"accept":[],"plausible":[]}`
		case strings.HasPrefix(prompt, "You are consolidating independently"):
			answer = `{"duplicates":[],"noise":[],"weak":[]}`
		case strings.Contains(prompt, "already_covered"):
			answer = `{"groups":[],"already_covered":[],"contradicted":[]}`
		default:
			t.Errorf("unexpected model request: %.140s", prompt)
			http.Error(w, "unexpected model request", http.StatusBadRequest)
			return
		}
		if request.Temperature == nil || *request.Temperature != 0 {
			t.Error("expected temperature zero")
		}
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, answer)
	}))
	defer api.Close()

	for _, test := range []struct {
		args        []string
		profile     v2.Profile
		agents      int
		environment string
	}{
		{nil, v2.ProfileFCRSA, 2, ""},
		{nil, v2.ProfileFCR, 1, "fcr"},
		{[]string{"--profile", "fcr-sa"}, v2.ProfileFCRSA, 2, "fcr"},
		{[]string{"--method", "fcr", "--profile", "fcr"}, v2.ProfileFCR, 1, "fcr-sa"},
		// Existing scripts must still run the original combination of agents.
		{[]string{"--profile", "only-GA"}, v2.ProfileFCR, 1, ""},
		{[]string{"--profile", "flashcodereview"}, v2.ProfileFCRSA, 2, ""},
	} {
		var stdout, stderr bytes.Buffer
		t.Setenv("FLASHREVIEW_PROFILE", test.environment)
		scenarioAgentCalls.Store(0)
		args := append([]string{"review", "--repo", repo, "--from", base, "--base-url", api.URL + "/v1",
			"--model", "fixture", "--format", "json", "--include-candidates"}, test.args...)
		if code := run(context.Background(), args, &stdout, &stderr); code != 0 {
			t.Fatalf("profile %s exited %d: %s\n%s", test.profile, code, stderr.String(), stdout.String())
		}
		var report v2.Report
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if report.Status != v2.Complete || report.Profile != test.profile ||
			report.Stages["evidence_initial"].Requests != test.agents {
			t.Fatalf("unexpected review report: %+v", report)
		}
		if report.Selection == nil || report.Selection.DiscoveryCandidates != 0 || len(report.Findings) != 1 ||
			report.Findings[0].StartLine != 1 || report.Stages["additional_context_review"].Requests != 1 ||
			report.Stages["review_qualification"].Requests != 1 || len(report.Warnings) != 0 {
			t.Fatalf("unexpected FCR report: %+v", report)
		}
		if got, want := scenarioAgentCalls.Load(), int32(test.agents-1); got != want {
			t.Fatalf("profile %s called the Scenario Agent %d times, want %d", test.profile, got, want)
		}
	}
}
