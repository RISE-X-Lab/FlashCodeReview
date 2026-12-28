package repository

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type Hit struct {
	Path string
	Line int
	Text string
}

var identifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z_0-9]{2,95}$`)

func ValidSymbol(symbol string) bool {
	return identifier.MatchString(symbol)
}

func (s *Snapshot) Search(ctx context.Context, side Side, symbol, path string) ([]Hit, error) {
	ref, ok := s.revision(side)
	if !ok || !ValidSymbol(symbol) || (path != "" && (!ValidPath(path) || sensitivePath(path))) {
		return nil, fmt.Errorf("invalid symbol search")
	}
	args := []string{"grep", "-I", "-n", "-z", "-F", "-w", "--threads=1", "-m", "3", "-e", symbol, ref, "--"}
	if path != "" {
		args = append(args, ":(literal)"+path)
	}
	data, err := s.git(ctx, maxSourceBytes, args...)
	if err != nil {
		return nil, err
	}
	return parseHits(string(data), ref, symbol, 3), nil
}

// OrderedMatches returns Git's literal substring matches in tree order. V2
// classifies the original search prefix before choosing evidence windows.
func (s *Snapshot) OrderedMatches(ctx context.Context, side Side, symbol, path string) ([]Hit, error) {
	ref, ok := s.revision(side)
	if !ok || !ValidSymbol(symbol) || (path != "" && (!ValidPath(path) || sensitivePath(path))) {
		return nil, fmt.Errorf("invalid symbol search")
	}
	args := []string{"grep", "-I", "-n", "-z", "-F", "--no-color", "-m", "101", "-e", symbol, ref, "--"}
	if path != "" {
		args = append(args, ":(literal)"+path)
	}
	var hits []Hit
	err := s.stream(ctx, func(reader io.Reader) (bool, error) {
		// The original search exposed only the first 100 matches. Read this
		// prefix and release Git instead of capturing the entire result.
		limit := &io.LimitedReader{R: reader, N: maxPatchBytes}
		input := bufio.NewReader(limit)
		for range 100 {
			file, err := input.ReadString(0)
			if errors.Is(err, io.EOF) {
				return limit.N == 0, nil
			}
			if err != nil {
				return false, err
			}
			number, err := input.ReadString(0)
			if err != nil {
				if errors.Is(err, io.EOF) && limit.N == 0 {
					return true, nil
				}
				return false, err
			}
			text, err := input.ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return false, err
			}
			if errors.Is(err, io.EOF) && limit.N == 0 {
				return true, nil
			}
			if hit, ok := decodeHit(strings.TrimSuffix(file, "\x00"), ref,
				strings.TrimSuffix(number, "\x00"), strings.TrimSuffix(text, "\n")); ok {
				hits = append(hits, hit)
			}
			if errors.Is(err, io.EOF) {
				return false, nil
			}
		}
		return true, nil
	}, args...)
	return hits, err
}

func decodeHits(data, ref string) []Hit {
	var hits []Hit
	for len(data) > 0 {
		file, rest, ok := strings.Cut(data, "\x00")
		if !ok {
			break
		}
		number, rest, ok := strings.Cut(rest, "\x00")
		if !ok {
			break
		}
		var text string
		text, data, _ = strings.Cut(rest, "\n")
		if hit, ok := decodeHit(file, ref, number, text); ok {
			hits = append(hits, hit)
		}
	}
	return hits
}

func decodeHit(file, ref, number, text string) (Hit, bool) {
	name, found := strings.CutPrefix(file, ref+":")
	line, err := strconv.Atoi(number)
	if !found || err != nil || line < 1 || !ValidPath(name) || sensitivePath(name) {
		return Hit{}, false
	}
	return Hit{Path: name, Line: line, Text: text}, true
}

func parseHits(data, ref, symbol string, maxHits int) []Hit {
	hits := decodeHits(data, ref)
	declaration := regexp.MustCompile(`\b(?:def|func|function|class|interface|type|fn|struct)\s+` + regexp.QuoteMeta(symbol) + `\b`)
	sort.SliceStable(hits, func(i, j int) bool {
		return declaration.MatchString(hits[i].Text) && !declaration.MatchString(hits[j].Text)
	})
	return hits[:min(len(hits), maxHits)]
}
