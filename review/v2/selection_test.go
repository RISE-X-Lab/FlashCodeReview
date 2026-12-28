package v2_test

import (
	"testing"

	v2 "github.com/RISE-X-Lab/FlashCodeReview/review/v2"
)

func TestSelectCommentsQualityNoveltyAndBatchBudgets(t *testing.T) {
	first := v2.Finding{Path: "main.go", Quote: "return c", Content: "If null, the caller will panic and should guard the value.", StartLine: 1, EndLine: 1}
	duplicate := first
	duplicate.Content += " Please add a guard."
	novelty := v2.Finding{Path: "main.go", Quote: "return count", Content: "Counters accumulate across retries.", StartLine: 2, EndLine: 2}
	ranked := v2.SelectComments([][]v2.Finding{{first, duplicate, novelty}})[0]
	if len(ranked) != 2 || ranked[0] != duplicate || ranked[1] != novelty {
		t.Fatalf("unexpected selected comments: %+v", ranked)
	}
	otherPR := first
	otherPR.Quote = "return callWithMuchLongerArguments()"
	batch := v2.SelectComments([][]v2.Finding{{first}, {otherPR}})
	if len(batch[0]) != 0 || len(batch[1]) != 1 || batch[1][0] != otherPR {
		t.Fatalf("unexpected batch budget: %+v", batch)
	}
}
