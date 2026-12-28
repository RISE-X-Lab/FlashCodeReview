package v2

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// SelectionSummary holds anchored findings before PR-level synthesis. The
// discovery counters refer to the batch selection protocol.
type SelectionSummary struct {
	PrimaryCandidates   int       `json:"primary_candidates"`
	DiscoveryCandidates int       `json:"discovery_candidates"`
	DiscoveryGroups     []int     `json:"discovery_groups"`
	Candidates          []Finding `json:"candidates,omitempty"`
}

var (
	selectionWords = regexp.MustCompile(`[a-z_][a-z0-9_]{2,}`)
	detailsBlock   = regexp.MustCompile(`(?s)<details>.*?</details>`)
)

type selectionCandidate struct {
	finding  Finding
	order    int
	quoteLen int
	textLen  int
	words    map[string]struct{}
	quality  float64
	dropped  bool
}

// SelectComments selects comments with equal quality and novelty weights. Each pool
// represents one PR in the original candidate order. Each PR competes within
// its own budget. For batch comparisons the budget is derived from
// overlapping ranges with the same path across all input pools. Selected
// findings are returned in original file-grouped order for scoring.
func SelectComments(pools [][]Finding) [][]Finding {
	ordered := make([][]selectionCandidate, len(pools))
	byPath := make(map[string][]*selectionCandidate)
	for i, pool := range pools {
		ordered[i] = orderCandidates(pool)
		for j := range ordered[i] {
			c := &ordered[i][j]
			byPath[c.finding.Path] = append(byPath[c.finding.Path], c)
		}
	}
	for _, candidates := range byPath {
		for i, a := range candidates {
			for _, b := range candidates[i+1:] {
				if max(a.finding.StartLine, b.finding.StartLine) > min(a.finding.EndLine, b.finding.EndLine) {
					continue
				}
				// Every overlapping pair
				// participates, even when a candidate has already lost.
				if preferForBudget(a, b) {
					b.dropped = true
				} else {
					a.dropped = true
				}
			}
		}
	}

	selected := make([][]Finding, len(pools))
	for i, candidates := range ordered {
		budget := 0
		for _, candidate := range candidates {
			if !candidate.dropped {
				budget++
			}
		}
		selected[i] = selectCandidates(candidates, budget)
	}
	return selected
}

func orderCandidates(findings []Finding) []selectionCandidate {
	byPath := make(map[string][]Finding)
	var paths []string
	for _, finding := range findings {
		if finding.Path == "" || strings.TrimSpace(detailsBlock.ReplaceAllString(finding.Content, "")) == "" {
			continue
		}
		if _, exists := byPath[finding.Path]; !exists {
			paths = append(paths, finding.Path)
		}
		byPath[finding.Path] = append(byPath[finding.Path], finding)
	}
	ordered := make([]selectionCandidate, 0, len(findings))
	for _, path := range paths {
		for _, finding := range byPath[path] {
			text := strings.ToLower(finding.Content)
			words := make(map[string]struct{})
			for _, word := range selectionWords.FindAllString(text, -1) {
				words[word] = struct{}{}
			}
			ordered = append(ordered, selectionCandidate{
				finding: finding, order: len(ordered), words: words, quality: commentQuality(finding, text, len(words)),
				quoteLen: utf8.RuneCountInString(finding.Quote), textLen: utf8.RuneCountInString(finding.Content),
			})
		}
	}
	return ordered
}

func preferForBudget(a, b *selectionCandidate) bool {
	switch {
	case a.quoteLen != b.quoteLen:
		return a.quoteLen > b.quoteLen
	case a.textLen != b.textLen:
		return a.textLen > b.textLen
	case a.finding.StartLine != b.finding.StartLine:
		return a.finding.StartLine < b.finding.StartLine
	default:
		return a.order <= b.order
	}
}

func commentQuality(finding Finding, text string, words int) float64 {
	var score float64
	if finding.Quote != "" {
		score += .22
	}
	if finding.Path != "" {
		score += .12
	}
	if finding.StartLine != 0 {
		score += .12
	}
	if hasKeyword(text, "because", "when ", "if ", "causes", "will ") {
		score += .14
	}
	if hasKeyword(text, "null", "crash", "incorrect", "fail", "leak", "race", "corrupt", "panic") {
		score += .14
	}
	if hasKeyword(text, "should", "ensure", "guard", "return") {
		score += .10
	}
	score += float64(min(words, 50)) / 500
	switch strings.ToLower(finding.Severity) {
	case "high":
		score += .08
	case "medium":
		score += .05
	case "low":
		score += .02
	}
	return score
}

func hasKeyword(text string, keywords ...string) bool {
	for _, keyword := range keywords {
		if strings.Contains(text, keyword) {
			return true
		}
	}
	return false
}

func selectCandidates(candidates []selectionCandidate, budget int) []Finding {
	selected := make([]Finding, 0, budget)
	similarity := make([]float64, len(candidates))
	picked := make([]bool, len(candidates))
	for range budget {
		best := -1
		var score float64
		for i, candidate := range candidates {
			if picked[i] {
				continue
			}
			value := candidate.quality + (1 - similarity[i])
			if best == -1 || value > score {
				best, score = i, value
			}
		}
		picked[best] = true
		for i, candidate := range candidates {
			if !picked[i] {
				similarity[i] = max(similarity[i], jaccard(candidate.words, candidates[best].words))
			}
		}
	}
	for i, candidate := range candidates {
		if picked[i] {
			selected = append(selected, candidate.finding)
		}
	}
	return selected
}

func jaccard(a, b map[string]struct{}) float64 {
	overlap := 0
	for word := range a {
		if _, ok := b[word]; ok {
			overlap++
		}
	}
	return float64(overlap) / float64(max(1, len(a)+len(b)-overlap))
}
