// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors
// Adapted from OpenCodeReview internal/agent/agent.go; see third_party/opencodereview/NOTICE.

package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

func filterTools() []Tool {
	return []Tool{
		{
			Type: "function",
			Function: Function{
				Name: "report_incorrect_comments",
				Description: "Report review comments that this diff proves to be factually wrong: either the code they target is absent from the diff, " +
					"or one diff line literally contradicts their central claim. For every id listed you must be able to name that line. " +
					"Do not use this for comments you merely find unconvincing, unverifiable, or low-value, nor for comments about memory safety, " +
					"concurrency, linkage consistency, unused parameters, or behavioral changes.",
				// Keep the schema order stable. encoding/json sorts these keys,
				// so the model reviews the evidence before listing comment IDs.
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"analysis": map[string]any{
							"type": "array",
							"description": "Work through every candidate comment BEFORE deciding. One entry per candidate: its id, " +
								"whether its subject hits the protected-subject veto (Step 1) or the value veto (Step 2), " +
								"the exact diff line that refutes it if any, and your final call. " +
								"Only ids you conclude here as removable may appear in comment_ids.",
							"items": map[string]any{"type": "string"},
						},
						"comment_ids": map[string]any{
							"type":        "array",
							"description": "IDs concluded removable in analysis, e.g. [\"c-0\", \"c-2\"]. Must not be empty.",
							"items":       map[string]any{"type": "string"},
						},
					},
					"required": []any{"analysis", "comment_ids"},
				},
			},
		},
		{
			Type: "function",
			Function: Function{
				Name: "approve_all_comments",
				Description: "Keep every review comment. Call this whenever no comment clears the removal bar — including when comments look doubtful, " +
					"cannot be verified from the diff alone, or seem minor. This is the expected outcome for most files.",
				Parameters: map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				},
			},
		},
	}
}

func (r *reviewRun) verifyGroupFindings(ctx context.Context, group changeGroup, patch string, result *groupResult) {
	// Number candidates in change-group order, preserving
	// the model's order within each file.
	perPath := make(map[string][]Finding)
	for _, finding := range result.findings {
		perPath[finding.Path] = append(perPath[finding.Path], finding)
	}
	ordered := make([]Finding, 0, len(result.findings))
	for _, file := range group.Diffs {
		ordered = append(ordered, perPath[file.path]...)
	}
	type comment struct {
		ID           string `json:"id"`
		Path         string `json:"path"`
		Content      string `json:"content"`
		ExistingCode string `json:"existing_code,omitempty"`
	}
	items := make([]comment, len(ordered))
	for i, finding := range ordered {
		items[i] = comment{fmt.Sprintf("c-%d", i), finding.Path, finding.Content, finding.Quote}
	}
	encoded, _ := json.Marshal(items)
	sorted := append([]string(nil), result.group.Files...)
	sort.Strings(sorted)
	messages := promptPair("review_filter_task", "{{path}}", strings.Join(sorted, ","),
		"{{diff}}", patch, "{{comments}}", string(encoded))
	if countTokens(messages[0].Content)+countTokens(messages[1].Content) > r.promptLimit {
		result.warnings = append(result.warnings, fmt.Sprintf("Group %d retained comments because its filter prompt exceeded the budget.", result.group.ID))
		return
	}
	reply, err := r.ask(ctx, result.metrics, "review_filter", messages, false, filterTools())
	if err != nil {
		result.warnings = append(result.warnings, fmt.Sprintf("Group %d retained comments after the factual filter failed.", result.group.ID))
		return
	}
	remove := filterIDs(reply, len(ordered))
	result.group.FilteredFindings = len(remove)
	if len(remove) > 0 {
		result.findings = result.findings[:0]
		for i, finding := range ordered {
			if _, removed := remove[i]; !removed {
				result.findings = append(result.findings, finding)
			}
		}
	}
}

func filterIDs(reply ChatResponse, total int) map[int]struct{} {
	var removed map[int]struct{}
	for _, call := range reply.ToolCalls {
		switch call.Function.Name {
		case "approve_all_comments":
			if removed == nil {
				removed = make(map[int]struct{})
			}
		case "report_incorrect_comments":
			var args struct {
				IDs []string `json:"comment_ids"`
			}
			if json.Unmarshal([]byte(call.Function.Arguments), &args) == nil {
				if removed == nil {
					removed = make(map[int]struct{})
				}
				addFilterIDs(removed, args.IDs, total)
			}
		}
	}
	if removed == nil {
		var ids []string
		if json.Unmarshal([]byte(stripFences(reply.Text)), &ids) == nil {
			removed = make(map[int]struct{})
			addFilterIDs(removed, ids, total)
		}
	}
	return removed
}

func addFilterIDs(result map[int]struct{}, ids []string, total int) {
	for _, id := range ids {
		var index int
		if _, err := fmt.Sscanf(id, "c-%d", &index); err == nil && index >= 0 && index < total &&
			id == fmt.Sprintf("c-%d", index) {
			result[index] = struct{}{}
		}
	}
}
