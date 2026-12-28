package repository

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/RISE-X-Lab/FlashCodeReview/internal/ocrfiles"
)

// EvidenceDiff reads a bounded patch or file summary for the pinned review range.
func (s *Snapshot) EvidenceDiff(ctx context.Context, mode, name string, lines int) (string, error) {
	args := []string{"diff", "--no-ext-diff", "--no-textconv"}
	switch mode {
	case "patch":
		if !ValidPath(name) || ocrfiles.IsSecretPath(name) || lines < 0 || lines > 12 {
			return "", errors.New("invalid review patch location")
		}
		args = append(args, fmt.Sprintf("--unified=%d", lines))
	case "sizes":
		args = append(args, "--numstat", "-z")
	case "renames":
		args = append(args, "--name-status", "--find-renames", "--diff-filter=R", "-z")
	default:
		return "", errors.New("invalid review diff mode")
	}
	args = append(args, s.MergeBase, s.Head, "--")
	if mode == "patch" {
		args = append(args, ":(literal)"+name)
	}
	out, err := s.git(ctx, maxPatchBytes, args...)
	return string(out), err
}

var reviewSymbol = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)

// ReviewMatches performs a bounded word search with the same path policy as source reads.
func (s *Snapshot) ReviewMatches(ctx context.Context, symbols []string) ([]Hit, error) {
	if len(symbols) == 0 || len(symbols) > 9 {
		return nil, errors.New("invalid review search")
	}
	for _, symbol := range symbols {
		if len(symbol) > 256 || !reviewSymbol.MatchString(symbol) {
			return nil, errors.New("invalid review search symbol")
		}
	}
	args := []string{"grep", "-n", "-z", "-I", "-w", "--threads=1"}
	if len(symbols) == 1 {
		args = append(args, "-F", "-m", "2", "-e", symbols[0])
	} else {
		args = append(args, "-E", "-e", "("+strings.Join(symbols, "|")+")")
	}
	out, err := s.git(ctx, maxPatchBytes, append(args, s.Head, "--")...)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	for _, entry := range strings.Split(string(out), "\n") {
		file, rest, ok := strings.Cut(entry, "\x00")
		name, pinned := strings.CutPrefix(file, s.Head+":")
		if !ok || !pinned || !ValidPath(name) || ocrfiles.IsSecretPath(name) {
			continue
		}
		number, text, ok := strings.Cut(rest, "\x00")
		line, err := strconv.Atoi(number)
		if ok && err == nil && line > 0 {
			hits = append(hits, Hit{Path: name, Line: line, Text: text})
		}
	}
	return hits, nil
}
