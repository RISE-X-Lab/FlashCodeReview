// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors
// Adapted for FlashCodeReview from OpenCodeReview. See third_party/opencodereview/NOTICE.

package v2

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

// The agents review the same change group. The Scenario Agent holds the
// caller, input and preconditions fixed when comparing the two snapshots.
type reviewAgent uint8

const (
	generalAgent reviewAgent = iota
	scenarioAgent
)

// The two agents use the same response fields and follow-up protocol.
var (
	generalAgentPrompt  = asset("assets/general_agent.md") + "\n\n" + asset("assets/agent_response.md")
	scenarioAgentPrompt = asset("assets/scenario_agent.md") + "\n\n" + asset("assets/agent_response.md")
)

func (agent reviewAgent) instructions() string {
	if agent == scenarioAgent {
		return scenarioAgentPrompt
	}
	return generalAgentPrompt
}

type candidateFinding struct {
	Path         string `json:"path"`
	ExistingCode string `json:"existing_code"`
	Content      string `json:"content"`
	Category     string `json:"category"`
	Severity     string `json:"severity"`
	Side         Side
	StartLine    int
	EndLine      int
}

type agentResponse struct {
	CheckedFiles     []string           `json:"checked_files"`
	Candidates       []candidateFinding `json:"comments"`
	FollowUpRequests []gitRead          `json:"needed_evidence"`
}

func (r *reviewRun) reviewGroup(ctx context.Context, id int, group changeGroup, allChanges []change, input Request) groupResult {
	general := r.runAgent(ctx, id, group, allChanges, input, generalAgent)
	if r.options.Profile != ProfileFCRSA || ctx.Err() != nil {
		return general
	}
	scenario := r.runAgent(ctx, id, group, allChanges, input, scenarioAgent)
	return poolAgentFindings(general, scenario)
}

// Pool in agent order, independent of completion order. PR-level synthesis
// later merges differently worded findings that need the same fix.
func poolAgentFindings(general, scenario groupResult) groupResult {
	for stage, usage := range scenario.metrics {
		accumulate(general.metrics, stage, usage)
	}
	if general.checked == nil {
		general.checked = make(map[string]bool)
	}
	for path := range scenario.checked {
		general.checked[path] = true
	}
	type identity struct {
		path, content string
	}
	seen := make(map[identity]bool)
	for _, finding := range general.findings {
		seen[identity{finding.Path, strings.Join(strings.Fields(finding.Content), " ")}] = true
	}
	for _, finding := range scenario.findings {
		key := identity{finding.Path, strings.Join(strings.Fields(finding.Content), " ")}
		if !seen[key] {
			general.findings = append(general.findings, finding)
			seen[key] = true
		}
	}
	general.warnings = append(general.warnings, scenario.warnings...)
	general.group.FollowUpBatches += scenario.group.FollowUpBatches
	general.group.ProposedFindings += scenario.group.ProposedFindings
	general.group.AnchoredFindings += scenario.group.AnchoredFindings
	general.group.FilteredFindings += scenario.group.FilteredFindings
	general.group.FollowUpRequests = append(general.group.FollowUpRequests, scenario.group.FollowUpRequests...)
	general.group.EvidenceTrace = append(general.group.EvidenceTrace, scenario.group.EvidenceTrace...)
	general.group.EvidenceTokensSaved += scenario.group.EvidenceTokensSaved
	return general
}

func (r *reviewRun) runAgent(ctx context.Context, id int, group changeGroup, allChanges []change, input Request, agent reviewAgent) groupResult {
	result := groupResult{
		group:   ChangeGroup{ID: id, Focus: group.Label, InitialSymbols: []string{}},
		metrics: make(map[string]Stage),
		reason:  "some assigned files could not be assessed with the available evidence",
	}
	for _, d := range group.Diffs {
		result.group.Files = append(result.group.Files, d.path)
	}
	if ctx.Err() != nil {
		result.reason = ctx.Err().Error()
		return result
	}
	patch := formatGroupDiff(group.Diffs)
	prompt := changeGroupPrompt(group.Diffs, allChanges, result.group.Files, patch, input)
	instruction := agent.instructions()
	initial := []Message{{Role: "system", Content: instruction}, {Role: "user", Content: prompt}}
	available := r.promptLimit - countTokens(instruction) - countTokens(prompt) - promptReserve
	if available < 0 {
		result.reason = "assigned diff and review rules exceed the prompt budget"
		return result
	}
	initialBudget := min(initialEvidenceTokenLimit, available*2/3)
	evidence := r.initialEvidenceForAgent(ctx, id, group.Diffs, initialBudget)
	rendered := evidence.render()
	evidence.initialTrace.InitialWindows = len(evidence.windows)
	evidence.initialTrace.InitialEvidenceTokens = countTokens(rendered)
	evidence.initialTrace.InitialEvidenceSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(rendered)))
	result.group.InitialEvidence = &evidence.initialTrace
	if evidence.symbols != nil {
		result.group.InitialSymbols = evidence.symbols
	}
	var duplicateLines map[evidenceCoordinate]string
	if r.options.CompactEvidence {
		duplicateLines = visibleDiffLines(group.Diffs)
	}
	request := func(final bool, feedback string) (*agentResponse, error) {
		return r.requestAgentReview(ctx, &result, group.Diffs, initial, evidence, duplicateLines, final, feedback)
	}
	initialResponse, err := request(false, "")
	reply, unresolved := initialResponse, false
	switch {
	case err != nil:
		if initialResponse != nil && ctx.Err() == nil {
			reply, err = request(true,
				"Previous response format error. Return the JSON object described above.")
		}
		if err != nil {
			result.reason = err.Error()
			return result
		}
		unresolved = len(reply.FollowUpRequests) != 0
	case len(initialResponse.FollowUpRequests) != 0:
		result.group.FollowUpBatches = 1
		evidence.remainingTokens += min(followUpTokenAllowance, available-initialBudget)
		requests := initialResponse.FollowUpRequests
		r.retrieveBatch(ctx, evidence, requests[:min(len(requests), maxFollowUpRequests)], true)
		result.group.FollowUpRequests = evidence.requests
		final, err := request(true, "")
		if err != nil {
			result.warnings = append(result.warnings, fmt.Sprintf("Group %d follow-up failed. Initial findings retained.", id))
			unresolved = true
		} else {
			reply, unresolved = final, len(final.FollowUpRequests) != 0 || (r.options.RepairFollowUpRequests && len(evidence.missing) != 0)
		}
	}
	result.anchorCandidates(group.Diffs, reply, unresolved)

	if !r.options.SkipGroupVerification && len(result.findings) != 0 {
		r.verifyGroupFindings(ctx, group, patch, &result)
	}
	return result
}

func (r *reviewRun) requestAgentReview(ctx context.Context, result *groupResult, diffs []change, initial []Message,
	evidence *agentEvidence, duplicateLines map[evidenceCoordinate]string, final bool, feedback string) (*agentResponse, error) {
	rendered, saved := compactEvidence(evidence, duplicateLines)
	evidenceMessage := "Code evidence from the Git snapshots:\n\n" + rendered
	stage := "evidence_initial"
	if final {
		evidenceMessage += "\nFinal round. Reassess the change using all available evidence. Return your findings and checked files with needed_evidence set to an empty array. Leave any unresolved file out of checked_files. " + feedback
		stage = "evidence_final"
	}
	if countTokens(initial[0].Content)+countTokens(initial[1].Content)+countTokens(evidenceMessage) > r.promptLimit {
		return nil, fmt.Errorf("review evidence exceeds the prompt budget")
	}
	messages := append(initial[:len(initial):len(initial)], Message{Role: "user", Content: evidenceMessage})
	response, err := r.ask(ctx, result.metrics, stage, messages, true, nil)
	if err != nil {
		return nil, err
	}
	result.group.EvidenceTokensSaved += saved
	if r.options.TraceEvidence {
		result.group.EvidenceTrace = append(result.group.EvidenceTrace, traceEvidence(stage, diffs, evidence.windows))
	}
	var reply agentResponse
	if err := json.Unmarshal([]byte(stripFences(response.Text)), &reply); err != nil || reply.CheckedFiles == nil || reply.Candidates == nil ||
		response.FinishReason == "length" || response.FinishReason == "max_tokens" {
		return &reply, fmt.Errorf("agent returned an incomplete or malformed JSON result")
	}
	return &reply, nil
}

func (result *groupResult) anchorCandidates(diffs []change, reply *agentResponse, unresolved bool) {
	assigned := make(map[string]*change, len(diffs))
	for i := range diffs {
		assigned[diffs[i].path] = &diffs[i]
	}
	result.checked = make(map[string]bool, len(reply.CheckedFiles))
	for _, file := range reply.CheckedFiles {
		if assigned[file] != nil {
			result.checked[file] = true
		}
	}
	if unresolved && len(result.checked) == len(assigned) {
		clear(result.checked)
	}
	result.group.ProposedFindings = len(reply.Candidates)
	for _, finding := range reply.Candidates {
		file := assigned[finding.Path]
		if file == nil {
			result.warnings = append(result.warnings, fmt.Sprintf("Group %d discarded a comment outside its assigned paths.", result.group.ID))
			continue
		}
		finding.StartLine, finding.EndLine, finding.Side = 0, 0, New
		if strings.TrimSpace(finding.Content) == "" || !anchorFinding(&finding, file) {
			delete(result.checked, finding.Path)
			result.warnings = append(result.warnings, fmt.Sprintf("Could not locate a comment in %q.", finding.Path))
			continue
		}
		result.findings = append(result.findings, Finding{
			Path: finding.Path, Side: finding.Side, StartLine: finding.StartLine, EndLine: finding.EndLine,
			Quote: finding.ExistingCode, Content: finding.Content, Category: finding.Category, Severity: finding.Severity,
		})
	}
	result.group.AnchoredFindings = len(result.findings)
}

func stripFences(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "```") && strings.HasSuffix(text, "```") {
		_, body, _ := strings.Cut(text, "\n")
		return strings.TrimSpace(strings.TrimSuffix(body, "```"))
	}
	return text
}
