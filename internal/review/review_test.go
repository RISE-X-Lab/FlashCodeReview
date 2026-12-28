package review

import (
	"testing"

	"github.com/RISE-X-Lab/FlashCodeReview/internal/repository"
)

func TestDecodePlanRequiresEveryFileExactlyOnce(t *testing.T) {
	files := []repository.File{{Path: "app.go"}, {Path: "contract.go"}, {Path: "store.go"}}
	for _, text := range []string{
		`{"groups":[{"focus":"contract","files":[1,2]}]}`,
		`{"groups":[{"focus":"contract","files":[1,2,2,3]}]}`,
		`{"groups":[{"focus":"contract","files":[1,2,4]}]}`,
	} {
		if _, err := decodePlan(text, files); err == nil {
			t.Errorf("invalid partition accepted: %s", text)
		}
	}
	groups, err := decodePlan(`{"groups":[{"focus":"contract","files":[1,2]},{"focus":"storage","files":[3]}]}`, files)
	if err != nil || len(groups) != 2 || groups[0].files[1].Path != "contract.go" {
		t.Fatalf("valid partition rejected: %v, %v", groups, err)
	}
}

func TestDuplicateReadsAndUnresolvedCoverage(t *testing.T) {
	seen := make(map[read]bool)
	asks := []read{{Path: "config.go", Line: 3}, {Path: "config.go", Line: 3, Side: repository.New}, {Path: "../secret"}}
	fresh := freshReads(asks, seen)
	if len(fresh) != 1 || fresh[0].Side != repository.New || len(freshReads(asks, seen)) != 0 {
		t.Fatalf("unexpected reads: %+v", fresh)
	}
	o := outcome{checked: make(map[string]bool)}
	g := group{files: []repository.File{{Path: "service.go"}}}
	o.accept(g, response{Checked: []string{"service.go"}, Needed: fresh}, &evidence{})
	if len(o.checked) != 0 {
		t.Errorf("marked unresolved group complete: %v", o.checked)
	}
}
