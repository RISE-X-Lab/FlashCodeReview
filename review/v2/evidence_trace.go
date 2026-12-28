package v2

import (
	"slices"
	"strconv"
	"strings"
)

// EvidenceTrace identifies complete, nonblank source lines included in an
// individual request. It records coordinates without copying source text.
type EvidenceTrace struct {
	Stage string   `json:"stage"`
	Lines []string `json:"lines"`
}

func traceEvidence(stage string, diffs []change, windows []sourceWindow) EvidenceTrace {
	positions := make(map[string]struct{})
	add := func(side, path string, line int, source string) {
		if path != "" && line > 0 && strings.TrimSpace(source) != "" && !strings.HasPrefix(source, "Subproject commit ") {
			positions[side+":"+path+":"+strconv.Itoa(line)] = struct{}{}
		}
	}
	for _, diff := range diffs {
		oldPath := diff.previous
		if oldPath == "" {
			oldPath = diff.path
		}
		for _, hunk := range diff.hunks {
			old, head := hunk.OldStart, hunk.NewStart
			for _, line := range hunk.Lines {
				if line.Type != hunkDeleted {
					add("head", diff.path, head, line.Content)
					head++
				}
				if line.Type != hunkAdded {
					if line.Type == hunkDeleted {
						add("merge_base", oldPath, old, line.Content)
					}
					old++
				}
			}
		}
	}
	for _, window := range windows {
		side := "head"
		if window.side == "old" {
			side = "merge_base"
		}
		for i, line := range window.lines {
			add(side, window.path, window.from+i, line)
		}
	}
	lines := make([]string, 0, len(positions))
	for position := range positions {
		lines = append(lines, position)
	}
	slices.Sort(lines)
	return EvidenceTrace{Stage: stage, Lines: lines}
}
