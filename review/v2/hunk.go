// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors
// Adapted from OpenCodeReview internal/diff/hunk.go; see third_party/opencodereview/NOTICE.

package v2

import (
	"regexp"
	"strconv"
	"strings"
)

// hunkLineType represents the type of a line in a diff hunk.
type hunkLineType int

const (
	hunkContext hunkLineType = iota // ' ' prefix: unchanged context line
	hunkAdded                       // '+' prefix: added line
	hunkDeleted                     // '-' prefix: removed line
)

// hunkLine is a single line within a hunk.
type hunkLine struct {
	Type    hunkLineType
	Content string // content without the leading +/-/ marker
}

// hunk represents one @@ ... @@ block in a unified diff.
type hunk struct {
	OldStart int        // starting line in the old file (1-indexed)
	OldCount int        // number of lines in the old file
	NewStart int        // starting line in the new file (1-indexed)
	NewCount int        // number of lines in the new file
	Lines    []hunkLine // all lines in sequence
}

var hunkHeaderRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// parseHunks parses raw unified diff text for a single file into a slice of hunks.
// Lines before the first @@ header (file-level headers like "diff --git", "---", "+++") are ignored.
func parseHunks(rawDiffText string) []hunk {
	lines := strings.Split(rawDiffText, "\n")
	var hunks []hunk
	var current *hunk

	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if m := hunkHeaderRe.FindStringSubmatch(line); m != nil {
			// Flush previous hunk
			if current != nil {
				hunks = append(hunks, *current)
			}
			oldStart, _ := strconv.Atoi(m[1])
			oldCount := 1
			if m[2] != "" {
				oldCount, _ = strconv.Atoi(m[2])
			}
			newStart, _ := strconv.Atoi(m[3])
			newCount := 1
			if m[4] != "" {
				newCount, _ = strconv.Atoi(m[4])
			}
			current = &hunk{
				OldStart: oldStart,
				OldCount: oldCount,
				NewStart: newStart,
				NewCount: newCount,
			}
			continue
		}

		if current == nil {
			continue // skip file-level headers and preamble
		}

		// Skip metadata lines that can appear inside hunks
		if strings.HasPrefix(line, "\\ No newline at end of file") {
			continue
		}
		// Stop processing if we hit another file's diff header
		if strings.HasPrefix(line, "diff --git ") {
			break
		}

		switch {
		case strings.HasPrefix(line, "+"):
			current.Lines = append(current.Lines, hunkLine{
				Type:    hunkAdded,
				Content: line[1:],
			})
		case strings.HasPrefix(line, "-"):
			current.Lines = append(current.Lines, hunkLine{
				Type:    hunkDeleted,
				Content: line[1:],
			})
		default:
			// Context line (' ' prefix) or other — treat as context
			content := line
			if len(content) > 0 && content[0] == ' ' {
				content = content[1:]
			}
			current.Lines = append(current.Lines, hunkLine{
				Type:    hunkContext,
				Content: content,
			})
		}
	}

	// Flush last hunk
	if current != nil {
		hunks = append(hunks, *current)
	}

	return hunks
}
