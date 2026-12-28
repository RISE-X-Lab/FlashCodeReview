package review

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/RISE-X-Lab/FlashCodeReview/internal/repository"
)

const (
	symbolLimit     = 12
	requestLimit    = 6
	prefetchBytes   = 14 << 10
	supplementBytes = 8 << 10
)

var symbolPatterns = []struct {
	pattern *regexp.Regexp
	weight  int
}{
	{regexp.MustCompile(`\.([a-zA-Z_][a-zA-Z_0-9]*)`), 3},
	{regexp.MustCompile(`\b([a-zA-Z_][a-zA-Z_0-9]*)\s*\(`), 2},
	{regexp.MustCompile(`["']([a-zA-Z_][a-zA-Z_0-9]*_[a-zA-Z_0-9]+)["']`), 1},
}

func rankSymbols(files []repository.File, limit int) []string {
	counts := make(map[string]int)
	var names []string
	for _, file := range files {
		for _, hunk := range file.Hunks {
			for _, line := range hunk.Changed {
				lineWeights := make(map[string]int)
				for _, pattern := range symbolPatterns {
					for _, match := range pattern.pattern.FindAllStringSubmatch(line.Text, -1) {
						symbol := match[1]
						if !repository.ValidSymbol(symbol) || commonSymbol(symbol) || lineWeights[symbol] > 0 {
							continue
						}
						lineWeights[symbol] = pattern.weight
						if counts[symbol] == 0 {
							names = append(names, symbol)
						}
						counts[symbol] += pattern.weight
					}
				}
			}
		}
	}
	slices.SortStableFunc(names, func(a, b string) int { return counts[b] - counts[a] })
	return names[:min(len(names), limit)]
}

func commonSymbol(symbol string) bool {
	switch symbol {
	case "assert", "await", "case", "catch", "class", "else", "except", "false", "for", "func", "function", "match",
		"new", "null", "return", "self", "switch", "throw", "true", "while", "with", "undefined":
		return true
	}
	return false
}

type read struct {
	Path   string          `json:"path,omitempty"`
	Side   repository.Side `json:"side,omitempty"`
	Line   lineHint        `json:"line,omitempty"`
	Symbol string          `json:"symbol,omitempty"`
}

type window struct {
	path  string
	side  repository.Side
	first int
	lines []string
}

func (w window) last() int { return w.first + len(w.lines) - 1 }

func (w window) render() string {
	var text strings.Builder
	fmt.Fprintf(&text, "File %q (%s, lines %d-%d)\n", w.path, w.side, w.first, w.last())
	for i, line := range w.lines {
		fmt.Fprintf(&text, "%d | %s\n", w.first+i, line)
	}
	return text.String()
}

type evidence struct {
	windows []window
	missing []read
	used    int
	limit   int
}

func (e *evidence) add(w window) bool {
	if len(w.lines) == 0 {
		return false
	}
	var overlap []int
	replaceCost := 0
	for i, existing := range e.windows {
		if w.path != existing.path || w.side != existing.side || w.last() < existing.first || existing.last() < w.first {
			continue
		}
		if existing.first <= w.first && existing.last() >= w.last() {
			return true
		}
		first, last := min(w.first, existing.first), max(w.last(), existing.last())
		merged := make([]string, last-first+1)
		copy(merged[existing.first-first:], existing.lines)
		copy(merged[w.first-first:], w.lines)
		w.first, w.lines = first, merged
		replaceCost += len(existing.render()) + 1
		overlap = append(overlap, i)
	}
	cost := len(w.render()) + 1
	if e.used+cost-replaceCost > e.limit {
		return false
	}
	for i := len(overlap) - 1; i >= 0; i-- {
		e.windows = slices.Delete(e.windows, overlap[i], overlap[i]+1)
	}
	e.windows = append(e.windows, w)
	e.used += cost - replaceCost
	return true
}

func (e *evidence) appendTo(text *strings.Builder) {
	for _, w := range e.windows {
		text.WriteString(w.render())
		text.WriteByte('\n')
	}
	for _, r := range e.missing {
		fmt.Fprintf(text, "Unavailable or outside the evidence budget: path %q, side %q, line %d, symbol %q.\n",
			r.Path, r.Side, r.Line, r.Symbol)
	}
}

func sourceWindow(ctx context.Context, repo *repository.Snapshot, side repository.Side, path string, first, last int) window {
	lines, err := repo.Lines(ctx, side, path)
	if err != nil {
		return window{}
	}
	return lineWindow(lines, side, path, first, last)
}

func lineWindow(lines []string, side repository.Side, path string, first, last int) window {
	first, last = max(1, first), min(len(lines), last)
	if last < first {
		return window{}
	}
	// Keep only the selected text alive, even when the source blob is large.
	body := strings.Clone(strings.Join(lines[first-1:last], "\n"))
	return window{path: path, side: side, first: first, lines: strings.Split(body, "\n")}
}

func prefetch(ctx context.Context, repo *repository.Snapshot, files []repository.File, symbols []string) *evidence {
	pack := &evidence{limit: prefetchBytes}
	for _, file := range files {
		if len(file.Hunks) == 0 || pack.used >= pack.limit || ctx.Err() != nil {
			continue
		}
		side, path := repository.New, file.Path
		if file.Status == 'D' {
			side, path = repository.Old, file.PreviousPath
		}
		lines, err := repo.Lines(ctx, side, path)
		if err != nil {
			continue
		}
		for _, hunk := range file.Hunks {
			start, count := hunk.NewStart, hunk.NewCount
			if side == repository.Old {
				start, count = hunk.OldStart, len(hunk.Changed)
			}
			first, last := start-6, start+min(30, count)+6
			if strings.HasSuffix(path, ".py") {
				if top, bottom, ok := pythonBlock(lines, start); ok {
					first, last = min(first, top), max(last, bottom)
				}
			}
			if !pack.add(lineWindow(lines, side, path, first, last)) {
				pack.add(lineWindow(lines, side, path, start-6, start+min(30, count)+6))
			}
		}
	}
	reads := make([]read, 0, len(symbols))
	for _, symbol := range symbols {
		reads = append(reads, read{Symbol: symbol, Side: repository.New})
	}
	pack.retrieve(ctx, repo, reads, false)
	pack.limit += supplementBytes
	return pack
}

func pythonBlock(lines []string, anchor int) (int, int, bool) {
	for i := min(len(lines), anchor) - 1; i >= max(0, anchor-70); i-- {
		line := strings.TrimLeft(lines[i], " \t")
		if !strings.HasPrefix(line, "def ") && !strings.HasPrefix(line, "async def ") {
			continue
		}
		indent := len(lines[i]) - len(line)
		for j := i + 1; j < min(i+70, len(lines)); j++ {
			body := strings.TrimLeft(lines[j], " \t")
			if body != "" && !strings.HasPrefix(body, "#") && len(lines[j])-len(body) <= indent {
				if j >= anchor {
					return i + 1, j, true
				}
				break
			}
			if j == len(lines)-1 {
				return i + 1, j + 1, true
			}
		}
	}
	return 0, 0, false
}

func (e *evidence) retrieve(ctx context.Context, repo *repository.Snapshot, reads []read, reportMissing bool) {
	results := make([][]window, len(reads))
	parallel(ctx, len(reads), 3, func(i int) {
		r := reads[i]
		if r.Symbol == "" {
			anchor := max(1, int(r.Line))
			results[i] = []window{sourceWindow(ctx, repo, r.Side, r.Path, anchor-12, anchor+24)}
			return
		}
		hits, err := repo.Search(ctx, r.Side, r.Symbol, r.Path)
		if err != nil {
			return
		}
		for _, hit := range hits {
			results[i] = append(results[i], sourceWindow(ctx, repo, r.Side, hit.Path, hit.Line-8, hit.Line+16))
		}
	})
	for i, r := range reads {
		found := false
		for _, w := range results[i] {
			found = e.add(w) || found
		}
		if reportMissing && !found {
			e.missing = append(e.missing, r)
		}
	}
}

func freshReads(asked []read, seen map[read]bool) []read {
	var reads []read
	for _, r := range asked {
		if r.Side == "" {
			r.Side = repository.New
		}
		if r.Line < 0 || r.Line > 10_000_000 || (r.Side != repository.New && r.Side != repository.Old) ||
			(r.Path != "" && !repository.ValidPath(r.Path)) ||
			(r.Symbol == "" && r.Path == "") || (r.Symbol != "" && !repository.ValidSymbol(r.Symbol)) ||
			seen[r] {
			continue
		}
		seen[r] = true
		reads = append(reads, r)
		if len(reads) == requestLimit {
			break
		}
	}
	return reads
}

func parallel(ctx context.Context, count, limit int, run func(int)) {
	if count <= 0 {
		return
	}
	if limit <= 1 {
		for i := 0; i < count && ctx.Err() == nil; i++ {
			run(i)
		}
		return
	}
	var queue atomic.Int64
	var workers sync.WaitGroup
	for i := 0; i < min(count, limit); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for ctx.Err() == nil {
				next := int(queue.Add(1)) - 1
				if next >= count {
					return
				}
				run(next)
			}
		}()
	}
	workers.Wait()
}
