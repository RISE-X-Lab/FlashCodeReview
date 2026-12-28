package v2

import (
	"slices"
	"strings"
	"testing"
)

func TestCompactEvidenceRequiresSamePositionSideAndText(t *testing.T) {
	source := "same meaningful source line containing a long description and value"
	diffs := []change{{path: "main.py", hunks: []hunk{{OldStart: 1, NewStart: 1}}}}
	for range 16 {
		diffs[0].hunks[0].Lines = append(diffs[0].hunks[0].Lines, hunkLine{Type: hunkAdded, Content: source})
	}
	evidence := &agentEvidence{windows: []sourceWindow{
		{path: "main.py", side: "new", from: 1, to: 17, lines: append(slices.Repeat([]string{source}, 16), "unique line")},
		{path: "main.py", side: "old", from: 1, to: 1, lines: []string{source}},
		{path: "other.py", side: "new", from: 1, to: 1, lines: []string{source}},
		{path: "main.py", side: "new", from: 1, to: 1, lines: []string{"different text"}},
	}}
	rendered, saved := compactEvidence(evidence, visibleDiffLines(diffs))
	for _, preserved := range []string{"17|unique line", "1|" + source, "1|different text", "overlap in assigned diff"} {
		if !strings.Contains(rendered, preserved) {
			t.Fatalf("missing %q in %s", preserved, rendered)
		}
	}
	if strings.Count(rendered, "1|"+source) != 2 || saved < 32 {
		t.Fatalf("unexpected savings %d or missing coordinate checks in %s", saved, rendered)
	}
}
