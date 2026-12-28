// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors
// Adapted from OpenCodeReview internal/agent/grouping.go; see third_party/opencodereview/NOTICE.

package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

func parseGroupingResponse(content string, diffs []change) ([]changeGroup, error) {
	content = strings.TrimSpace(content)
	// Strip markdown code fences if present
	if strings.HasPrefix(content, "```") {
		lines := strings.Split(content, "\n")
		if len(lines) >= 2 {
			lines = lines[1:]
		}
		if len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[len(lines)-1]), "```") {
			lines = lines[:len(lines)-1]
		}
		content = strings.Join(lines, "\n")
	}

	var resp []groupingResponse
	if err := json.Unmarshal([]byte(content), &resp); err != nil {
		// The caller falls back to one group per file.
		return nil, fmt.Errorf("parse grouping JSON: %w", err)
	}

	seen := make([]bool, len(diffs))
	var groups []changeGroup

	for _, g := range resp {
		var groupDiffs []change
		for _, idx := range g.Files {
			if idx < 0 || idx >= len(diffs) {
				continue
			}
			if seen[idx] {
				// Skip duplicate — file already assigned to an earlier group.
				continue
			}
			seen[idx] = true
			groupDiffs = append(groupDiffs, diffs[idx])
		}
		if len(groupDiffs) > 0 {
			groups = append(groups, changeGroup{Label: g.Label, Diffs: groupDiffs})
		}
	}

	// Give each unassigned file its own group.
	for i, d := range diffs {
		if !seen[i] {
			groups = append(groups, changeGroup{Label: d.path, Diffs: []change{d}})
		}
	}

	// Enforce max files per group
	groups = enforceMaxFilesPerGroup(groups)

	return groups, nil
}

// enforceMaxFilesPerGroup splits groups that exceed maxFilesPerGroup into smaller chunks.
func enforceMaxFilesPerGroup(groups []changeGroup) []changeGroup {
	var result []changeGroup
	for _, g := range groups {
		if len(g.Diffs) <= maxFilesPerGroup {
			result = append(result, g)
			continue
		}
		for i := 0; i < len(g.Diffs); i += maxFilesPerGroup {
			end := i + maxFilesPerGroup
			if end > len(g.Diffs) {
				end = len(g.Diffs)
			}
			result = append(result, changeGroup{
				Label: g.Label,
				Diffs: g.Diffs[i:end],
			})
		}
	}
	return result
}

// enforceGroupTokenBudget splits groups whose combined diffs exceed the token limit.
func enforceGroupTokenBudget(groups []changeGroup, tokenLimit int) []changeGroup {
	if tokenLimit <= 0 {
		return groups
	}
	var result []changeGroup
	for _, g := range groups {
		total := int64(0)
		for _, d := range g.Diffs {
			total += int64(d.tokens)
		}
		if total <= int64(tokenLimit) {
			result = append(result, g)
		} else {
			for _, d := range g.Diffs {
				result = append(result, changeGroup{
					Label: g.Label + " (split: " + d.path + ")",
					Diffs: []change{d},
				})
			}
		}
	}
	return result
}

func groupFilesSeparately(diffs []change) []changeGroup {
	groups := make([]changeGroup, 0, len(diffs))
	for _, d := range diffs {
		groups = append(groups, changeGroup{
			Label: d.path,
			Diffs: []change{d},
		})
	}
	return groups
}

const maxFilesPerGroup = 10

// A changeGroup owns the diffs for one set of related files (G_i).
// Its evidence may include dependencies outside the group.
type changeGroup struct {
	Label string
	Diffs []change
}

type groupingResponse struct {
	Label string `json:"label"`
	Files []int  `json:"files"`
}

func (r *reviewRun) groupChanges(ctx context.Context, changes []change, report *Report) []changeGroup {
	switch len(changes) {
	case 0, 1:
		return groupFilesSeparately(changes)
	case 2, 3:
		churn := 0
		for _, file := range changes {
			churn += file.added + file.deleted
		}
		if churn < 200 {
			return enforceGroupTokenBudget([]changeGroup{{Label: "small change set", Diffs: changes}}, r.promptLimit)
		}
		return groupFilesSeparately(changes)
	}
	var files strings.Builder
	for i, file := range changes {
		fmt.Fprintf(&files, "[%d] %s\n", i, formatChange(file))
	}
	messages := promptPair("grouping_task", "{{file_list}}", files.String())
	reply, err := r.ask(ctx, report.Stages, "grouping", messages, false, nil)
	if err == nil {
		groups, parseErr := parseGroupingResponse(reply.Text, changes)
		if parseErr == nil {
			return enforceGroupTokenBudget(groups, r.promptLimit)
		}
	}
	report.Warnings = append(report.Warnings, "File grouping unavailable; reviewed the selected files individually.")
	return groupFilesSeparately(changes)
}
