package v2_test

import (
	"context"
	"strings"
	"testing"

	v2 "github.com/RISE-X-Lab/FlashCodeReview/review/v2"
)

func TestEvidenceRepairReadsDeclaredFunction(t *testing.T) {
	req := fixture(t)
	req.Paths = []string{"main.py"}
	calls := 0
	provider := providerFunc(func(_ context.Context, call v2.ChatRequest) (v2.ChatResponse, error) {
		calls++
		switch calls {
		case 1:
			return answer(`{"checked_files":[],"comments":[],"needed_evidence":[{"path":"impl.py","symbol":"def calculate","side":"new"}]}`), nil
		case 2:
			if !strings.Contains(call.Messages[2].Content, "def calculate(value):") ||
				strings.Contains(call.Messages[2].Content, "Requested material unavailable") {
				t.Fatal("declared function was not recovered")
			}
			return answer(`{"checked_files":["main.py"],"comments":[],"needed_evidence":[]}`), nil
		default:
			t.Fatal("unexpected request")
			return v2.ChatResponse{}, nil
		}
	})
	report, err := v2.ReviewCandidates(context.Background(), req, provider, v2.Options{RepairFollowUpRequests: true})
	if err != nil {
		t.Fatal(err)
	}
	trace := report.Groups[0].FollowUpRequests
	if report.Status != v2.Complete || len(trace) != 1 || trace[0].Status != "read" ||
		trace[0].OriginalSymbol != "def calculate" || trace[0].Symbol != "calculate" {
		t.Fatalf("unexpected result: %+v", report)
	}
}

func TestUnresolvedEvidenceRemainsPartial(t *testing.T) {
	req := fixture(t)
	req.Paths = []string{"main.py"}
	calls := 0
	provider := providerFunc(func(_ context.Context, call v2.ChatRequest) (v2.ChatResponse, error) {
		calls++
		if calls == 1 {
			return answer(`{"checked_files":["main.py"],"comments":[],"needed_evidence":[{"path":"impl.py","symbol":"does_not_exist"}]}`), nil
		}
		return answer(`{"checked_files":["main.py"],"comments":[],"needed_evidence":[]}`), nil
	})
	report, err := v2.ReviewCandidates(context.Background(), req, provider, v2.Options{RepairFollowUpRequests: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != v2.Partial || report.Groups[0].FollowUpRequests[0].Status != "unavailable" {
		t.Fatalf("unresolved evidence reported complete: %+v", report)
	}
}
