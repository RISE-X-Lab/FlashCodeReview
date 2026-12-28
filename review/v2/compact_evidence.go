package v2

import (
	"fmt"
	"strings"
)

type evidenceCoordinate struct {
	path string
	side string
	line int
}

func visibleDiffLines(diffs []change) map[evidenceCoordinate]string {
	lines := make(map[evidenceCoordinate]string)
	for _, d := range diffs {
		oldPath := d.previous
		if oldPath == "" {
			oldPath = d.path
		}
		for _, hunk := range d.hunks {
			old, head := hunk.OldStart, hunk.NewStart
			for _, line := range hunk.Lines {
				if line.Type != hunkAdded {
					lines[evidenceCoordinate{oldPath, "old", old}] = line.Content
					old++
				}
				if line.Type != hunkDeleted {
					lines[evidenceCoordinate{d.path, "new", head}] = line.Content
					head++
				}
			}
		}
	}
	return lines
}

// compactEvidence keeps the original retrieval budget and removes a line
// only when this very request already has the same path, side, number and text.
func compactEvidence(evidence *agentEvidence, visible map[evidenceCoordinate]string) (string, int) {
	original := evidence.render()
	if len(visible) == 0 {
		return original, 0
	}
	var out strings.Builder
	out.WriteString("A window marked 'overlap in assigned diff' omits only verbatim lines already in the assigned diff at the same path, side and line number. Use the diff hunk ranges for those lines.\n\n")
	for _, window := range evidence.windows {
		omitted := 0
		var body strings.Builder
		for i, source := range window.lines {
			line := window.from + i
			text, ok := visible[evidenceCoordinate{window.path, window.side, line}]
			if ok && text == source {
				omitted++
				continue
			}
			fmt.Fprintf(&body, "%d|%s\n", line, source)
		}
		if omitted == 0 {
			out.WriteString(window.render())
		} else {
			fmt.Fprintf(&out, "File: %s (%s, lines %d-%d, overlap in assigned diff)\n%s",
				window.path, window.side, window.from, window.to, &body)
		}
		out.WriteString("\n\n")
	}
	for _, item := range evidence.missing {
		fmt.Fprintf(&out, "Requested material unavailable or outside the evidence budget (path %q, line %d, symbol %q, side %q).\n",
			item.Path, item.Line, item.Symbol, item.Side)
	}
	result := out.String()
	saved := countTokens(original) - countTokens(result)
	if saved < 32 {
		return original, 0
	}
	return result, saved
}
