// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors
// Adapted from OpenCodeReview internal/reviewtask/evidence_context.go; see third_party/opencodereview/NOTICE.

package v2

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RISE-X-Lab/FlashCodeReview/internal/ocrfiles"
	"github.com/RISE-X-Lab/FlashCodeReview/internal/repository"
)

const (
	promptReserve             = 400
	initialEvidenceTokenLimit = 3500
	followUpTokenAllowance    = 2000
	maxFollowUpRequests       = 6
	DefaultInitialSymbolLimit = 6
	MaxInitialSymbolLimit     = 80
)

var (
	evidenceIdentifier  = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]{2,95}$")
	evidenceReferences  = regexp.MustCompile("(?:[.]([A-Za-z_][A-Za-z0-9_]{2,95})|([A-Za-z_][A-Za-z0-9_]{2,95})[ \\t]*\\(|[\"']([a-zA-Z][A-Za-z0-9]*_[A-Za-z0-9_]+)[\"'])")
	evidenceDefinition  = regexp.MustCompile("^(?:(?:async|export|pub|public|private|static)\\s+)*(?:def|func|function|class|fn)\\s+")
	evidenceDeclaration = regexp.MustCompile("^(?:(?:async|export|pub|public|private|static)\\s+)*(?:def|func|function|class|fn)\\s+([A-Za-z_][A-Za-z0-9_]{2,95})(?:\\s*\\(.*)?\\s*:?$")
)

// FollowUpRequestTrace describes a request for missing evidence.
type FollowUpRequestTrace struct {
	Path           string `json:"path"`
	Symbol         string `json:"symbol,omitempty"`
	OriginalSymbol string `json:"original_symbol,omitempty"`
	Status         string `json:"status"`
}

type gitRead struct {
	Path   string `json:"path"`
	Line   int    `json:"line,omitempty"`
	Symbol string `json:"symbol,omitempty"`
	Side   string `json:"side,omitempty"`
}

type sourceWindow struct {
	path, side string
	from, to   int
	lines      []string
}

func (window sourceWindow) render() string {
	var body strings.Builder
	fmt.Fprintf(&body, "File: %s (%s, lines %d-%d)\n", window.path, window.side, window.from, window.to)
	for i, line := range window.lines {
		fmt.Fprintf(&body, "%d|%s\n", window.from+i, line)
	}
	return body.String()
}

// Each agent starts with the group's initial windows. Its follow-up reads
// extend only its own copy, using any unspent initial evidence tokens.
type agentEvidence struct {
	remainingTokens int
	symbols         []string
	windows         []sourceWindow
	missing         []gitRead
	initialTrace    InitialEvidenceTrace
	requests        []FollowUpRequestTrace
}

// InitialEvidenceTrace summarizes the source windows gathered before reasoning.
type InitialEvidenceTrace struct {
	Candidates            int    `json:"candidates"`
	SymbolSearches        int    `json:"symbol_searches"`
	HunkWindows           int    `json:"hunk_windows"`
	InitialWindows        int    `json:"initial_windows"`
	InitialEvidenceTokens int    `json:"initial_evidence_tokens"`
	InitialEvidenceSHA256 string `json:"initial_evidence_sha256"`
}

func (p *agentEvidence) add(window sourceWindow) bool {
	if len(window.lines) == 0 {
		return false
	}
	var replaced []int
	available := p.remainingTokens
	for i, previous := range p.windows {
		if previous.path != window.path || previous.side != window.side || previous.to < window.from || window.to < previous.from {
			continue
		}
		if previous.from <= window.from && previous.to >= window.to {
			return true
		}
		from, to := min(window.from, previous.from), max(window.to, previous.to)
		lines := make([]string, to-from+1)
		copy(lines[window.from-from:], window.lines)
		copy(lines[previous.from-from:], previous.lines)
		window.from, window.to, window.lines = from, to, lines
		replaced = append(replaced, i)
		available += countTokens(previous.render()) + 12
	}
	cost := countTokens(window.render()) + 12
	if cost > available {
		return false
	}
	for i := len(replaced) - 1; i >= 0; i-- {
		index := replaced[i]
		p.windows = slices.Delete(p.windows, index, index+1)
	}
	p.remainingTokens = available - cost
	p.windows = append(p.windows, window)
	return true
}

func (p *agentEvidence) render() string {
	var out strings.Builder
	for _, item := range p.windows {
		out.WriteString(item.render())
		out.WriteString("\n\n")
	}
	for _, item := range p.missing {
		fmt.Fprintf(&out, "Requested material unavailable or outside the evidence budget (path %q, line %d, symbol %q, side %q).\n",
			item.Path, item.Line, item.Symbol, item.Side)
	}
	return out.String()
}

// Gather local windows around edits, then search for definitions, uses and
// tests of the highest-ranked symbols from added and deleted lines.
func (r *reviewRun) gatherInitialEvidence(ctx context.Context, diffs []change, budget int) *agentEvidence {
	evidence := &agentEvidence{remainingTokens: budget}
	weights := make(map[string]int)
	calls := make(map[string]bool)
	var terms []string
	for _, change := range diffs {
		lines := strings.Split(strings.TrimSuffix(change.source, "\n"), "\n")
		for _, hunk := range change.hunks {
			if change.source != "" {
				start := max(1, hunk.NewStart-6)
				end := min(len(lines), hunk.NewStart+min(hunk.NewCount, 30)+6)
				if start <= end {
					start, end = enclosingPythonFunction(change.path, lines, start, end, hunk.NewStart)
					window := sourceWindow{change.path, "new", start, end, lines[start-1 : end]}
					if len(window.render()) <= 7500 {
						evidence.add(window)
					}
				}
			}
			for _, line := range hunk.Lines {
				if line.Type == hunkContext {
					continue
				}
				for _, match := range evidenceReferences.FindAllStringSubmatch(line.Content, -1) {
					for priority, name := range match[1:] {
						if !evidenceIdentifier.MatchString(name) {
							continue
						}
						if weights[name] == 0 {
							terms = append(terms, name)
						}
						weights[name] += 3 - priority
						if priority == 1 {
							calls[name] = true
						}
					}
				}
			}
		}
	}
	if r.options.PrioritizeCalledSymbols {
		builtins := map[string]bool{"len": true, "str": true, "int": true, "float": true, "bool": true,
			"list": true, "dict": true, "set": true, "tuple": true, "isinstance": true, "hasattr": true,
			"getattr": true, "setattr": true, "range": true, "print": true, "min": true, "max": true,
			"sum": true, "type": true, "super": true, "enumerate": true, "zip": true}
		slices.SortStableFunc(terms, func(a, b string) int {
			class := func(name string) int {
				if builtins[name] {
					return 2
				}
				if calls[name] {
					return 0
				}
				return 1
			}
			if class(a) != class(b) {
				return class(a) - class(b)
			}
			return weights[b] - weights[a]
		})
	} else {
		slices.SortStableFunc(terms, func(a, b string) int { return weights[b] - weights[a] })
	}
	var reads []gitRead
	evidence.initialTrace.Candidates = len(terms)
	evidence.initialTrace.HunkWindows = len(evidence.windows)
	evidence.symbols = terms[:min(len(terms), r.initialSymbolLimit)]
	for _, term := range evidence.symbols {
		reads = append(reads, gitRead{Symbol: term, Side: "new"})
	}
	if evidence.remainingTokens > 0 {
		evidence.initialTrace.SymbolSearches = len(reads)
	}
	r.retrieveBatch(ctx, evidence, reads, false)
	return evidence
}

func enclosingPythonFunction(path string, lines []string, start, end, anchor int) (int, int) {
	if !strings.HasSuffix(path, ".py") {
		return start, end
	}
	for i := min(anchor, len(lines)) - 1; i >= max(0, anchor-80); i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "def ") && !strings.HasPrefix(line, "async def ") {
			continue
		}
		indent := len(lines[i]) - len(strings.TrimLeft(lines[i], " \t"))
		for j := i + 1; j < min(len(lines), i+80); j++ {
			text := strings.TrimSpace(lines[j])
			if text != "" && !strings.HasPrefix(text, "#") &&
				len(lines[j])-len(strings.TrimLeft(lines[j], " \t")) <= indent {
				if i+1 <= anchor && anchor <= j {
					return min(start, i+1), max(end, j)
				}
				break
			}
			if j == len(lines)-1 {
				return min(start, i+1), j + 1
			}
		}
		break
	}
	return start, end
}

// Resolve distinct Git reads in parallel. Merge windows in request order
// so scheduling cannot change which evidence fits in the token budget.
func (r *reviewRun) retrieveBatch(ctx context.Context, evidence *agentEvidence, requests []gitRead, followUp bool) {
	if evidence.remainingTokens <= 0 && !followUp {
		return
	}
	originals := append([]gitRead(nil), requests...)
	requests = append([]gitRead(nil), requests...)
	if followUp && r.options.RepairFollowUpRequests {
		for i := range requests {
			if match := evidenceDeclaration.FindStringSubmatch(strings.TrimSpace(requests[i].Symbol)); len(match) == 2 {
				requests[i].Symbol = match[1]
			}
		}
	}
	results := make([][]sourceWindow, len(requests))
	var workers sync.WaitGroup
	seen := make(map[gitRead]bool)
	for i, read := range requests {
		if seen[read] {
			continue
		}
		seen[read] = true
		workers.Add(1)
		go func() {
			defer workers.Done()
			results[i] = r.resolveGitRead(ctx, read)
		}()
	}
	workers.Wait()
	clear(seen)
	for i, read := range requests {
		if seen[read] {
			continue
		}
		seen[read] = true
		found := false
		for _, item := range results[i] {
			found = evidence.add(item) || found
		}
		if !found && followUp {
			evidence.missing = append(evidence.missing, read)
		}
		if followUp && r.options.RepairFollowUpRequests {
			status := "read"
			if !evidenceIdentifier.MatchString(read.Symbol) && read.Symbol != "" {
				status = "invalid_symbol"
			} else if len(results[i]) == 0 {
				status = "unavailable"
			} else if !found {
				status = "budget_exceeded"
			}
			trace := FollowUpRequestTrace{Path: read.Path, Symbol: read.Symbol, Status: status}
			if originals[i].Symbol != read.Symbol {
				trace.OriginalSymbol = originals[i].Symbol
			}
			evidence.requests = append(evidence.requests, trace)
		}
	}
}

func (r *reviewRun) resolveGitRead(ctx context.Context, read gitRead) []sourceWindow {
	if read.Side == "" {
		read.Side = "new"
	}
	if read.Line < 0 || read.Line > 10_000_000 || len(read.Path) > 1024 || (read.Side != "new" && read.Side != "old") {
		return nil
	}
	if read.Symbol == "" {
		window, ok := r.readSourceWindow(ctx, read.Path, read.Side, max(1, read.Line-12), max(1, read.Line)+24)
		if ok {
			return []sourceWindow{window}
		}
		return nil
	}
	if !evidenceIdentifier.MatchString(read.Symbol) || ocrfiles.IsSecretPath(read.Path) {
		return nil
	}
	searchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	hits, err := r.repo.OrderedMatches(searchCtx, repository.Side(read.Side), read.Symbol, read.Path)
	if err != nil {
		return nil
	}
	var selected [3]repository.Hit
	word := regexp.MustCompile(`\b` + read.Symbol + `\b`)
	for _, hit := range hits {
		if ocrfiles.IsSecretPath(hit.Path) || !word.MatchString(hit.Text) {
			continue
		}
		class := 1
		base := hit.Path[strings.LastIndex(hit.Path, "/")+1:]
		switch {
		case strings.HasPrefix(hit.Path, "tests/") || strings.Contains(hit.Path, "/tests/") ||
			strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.go"):
			class = 2
		case evidenceDefinition.MatchString(strings.TrimSpace(hit.Text)):
			class = 0
		}
		if selected[class].Path == "" {
			selected[class] = hit
		}
	}
	var results []sourceWindow
	for _, hit := range selected {
		if hit.Path != "" {
			if window, ok := r.readSourceWindow(ctx, hit.Path, read.Side, max(1, hit.Line-5), hit.Line+24); ok {
				results = append(results, window)
			}
		}
	}
	return results
}

func (r *reviewRun) readSourceWindow(ctx context.Context, path, side string, start, end int) (sourceWindow, bool) {
	if ocrfiles.IsSecretPath(path) {
		return sourceWindow{}, false
	}
	readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	lines, err := r.repo.SourceWindow(readCtx, repository.Side(side), path, start, end)
	if err != nil || len(lines) == 0 {
		return sourceWindow{}, false
	}
	return sourceWindow{path, side, start, start + len(lines) - 1, lines}, true
}
