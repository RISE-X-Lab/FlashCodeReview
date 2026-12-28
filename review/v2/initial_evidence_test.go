package v2_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	v2 "github.com/RISE-X-Lab/FlashCodeReview/review/v2"
)

func TestZeroSymbolBudgetKeepsLocalWindowsAndFollowUpReads(t *testing.T) {
	req := fixture(t)
	req.Paths = []string{"main.py"}
	zero := 0
	calls := 0
	provider := providerFunc(func(_ context.Context, call v2.ChatRequest) (v2.ChatResponse, error) {
		calls++
		evidence := call.Messages[2].Content
		if !strings.Contains(evidence, "File: main.py (new,") {
			t.Fatal("local hunk evidence disappeared")
		}
		switch calls {
		case 1:
			if strings.Contains(evidence, "File: impl.py") {
				t.Fatal("a zero initial symbol budget ran a symbol search")
			}
			return answer(`{"checked_files":[],"comments":[],"needed_evidence":[{"path":"impl.py","symbol":"calculate"}]}`), nil
		case 2:
			if !strings.Contains(evidence, "File: impl.py") {
				t.Fatal("a zero initial symbol budget blocked a requested read")
			}
			return answer(`{"checked_files":["main.py"],"comments":[],"needed_evidence":[]}`), nil
		default:
			t.Fatalf("unexpected request %d", calls)
			return v2.ChatResponse{}, nil
		}
	})
	report, err := v2.ReviewCandidates(context.Background(), req, provider, v2.Options{InitialSymbolLimit: &zero})
	if err != nil {
		t.Fatal(err)
	}
	group := report.Groups[0]
	if report.Status != v2.Complete || calls != 2 || group.FollowUpBatches != 1 ||
		len(group.InitialSymbols) != 0 || group.InitialEvidence.SymbolSearches != 0 || group.InitialEvidence.Candidates == 0 ||
		group.InitialEvidence.InitialWindows == 0 || group.InitialEvidence.InitialWindows != group.InitialEvidence.HunkWindows {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestAgentsShareInitialEvidenceAndKeepFollowUpReadsIndependent(t *testing.T) {
	req := fixture(t)
	req.Paths = []string{"main.py"}
	var lock sync.Mutex
	initial := make(map[string]string)
	provider := providerFunc(func(_ context.Context, call v2.ChatRequest) (v2.ChatResponse, error) {
		prompt, evidence := call.Messages[0].Content, call.Messages[2].Content
		side, want, other := "new", "'next'", "'baseline'"
		if strings.HasPrefix(prompt, "You are the Scenario Agent") {
			side, want, other = "old", "'baseline'", "'next'"
		} else if !strings.HasPrefix(prompt, "You are the General Agent") {
			t.Errorf("unknown agent instructions: %.80s", prompt)
		}
		if !strings.Contains(evidence, "Final round.") {
			lock.Lock()
			initial[side] = evidence
			lock.Unlock()
			return answer(`{"checked_files":[],"comments":[],"needed_evidence":[{"path":"contract.py","line":1,"side":"` + side + `"}]}`), nil
		}
		if !strings.Contains(evidence, want) || strings.Contains(evidence, other) {
			t.Errorf("agent requested %s snapshot and received:\n%s", side, evidence)
		}
		return answer(`{"checked_files":["main.py"],"comments":[],"needed_evidence":[]}`), nil
	})
	report, err := v2.ReviewCandidates(context.Background(), req, provider, v2.Options{
		Profile: v2.ProfileFCRSA, Concurrency: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if initial["old"] != initial["new"] || !strings.Contains(initial["new"], "File: impl.py") {
		t.Fatal("expected the same initial evidence for both agents")
	}
	if report.Status != v2.Complete || report.Groups[0].FollowUpBatches != 2 ||
		report.Stages["evidence_initial"].Requests != 2 || report.Stages["evidence_final"].Requests != 2 {
		t.Fatalf("expected one follow-up batch per agent: %+v", report)
	}
}
