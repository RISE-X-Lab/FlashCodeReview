package repository

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

type File struct {
	Path         string
	PreviousPath string
	Status       byte
	Gitlink      bool
	Patch        string
	Hunks        []Hunk
	Unreviewable string
}

type Hunk struct {
	OldStart int
	NewStart int
	NewCount int
	Changed  []Change
	Context  []Change
}

type Change struct {
	Side   Side
	Number int
	Text   string
}

var hunkHeader = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)
var submoduleMode = regexp.MustCompile(`(?m)^(?:index [^\n]+|(?:old|new|new file|deleted file) mode) 160000$`)

func (s *Snapshot) Files(ctx context.Context) ([]File, error) {
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--find-renames", "-l1000", "--ignore-submodules=none", "--submodule=short"}
	refs := []string{s.MergeBase, s.Head, "--"}
	names, err := s.git(ctx, maxPatchBytes, append(append([]string{}, args...), append([]string{"--name-status", "-z"}, refs...)...)...)
	if err != nil {
		return nil, err
	}
	files, err := parseNames(names)
	if err != nil || len(files) == 0 {
		return files, err
	}
	patch, err := s.git(ctx, maxPatchBytes, append(args, append([]string{"--patch", "--full-index", "--unified=3", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", "--output-indicator-new=+", "--output-indicator-old=-", "--output-indicator-context= "}, refs...)...)...)
	if err != nil {
		return nil, err
	}
	parts := splitPatch(patch)
	if len(parts) != len(files) {
		return nil, fmt.Errorf("git listed %d changes but emitted %d patches", len(files), len(parts))
	}
	for i, file := range files {
		part := parts[i]
		_, metadata, _ := bytes.Cut(part, []byte("\n"))
		switch {
		case !ValidPath(file.Path) || !ValidPath(file.PreviousPath):
			files[i].Unreviewable = "unsupported Git path"
		case sensitivePath(file.Path) || sensitivePath(file.PreviousPath):
			files[i].Unreviewable = "credential-bearing path"
		case !utf8.Valid(part) || bytes.Contains(metadata, []byte("\nBinary files ")) || bytes.HasPrefix(metadata, []byte("Binary files ")):
			files[i].Unreviewable = "binary or non-UTF-8 change"
		default:
			files[i].Gitlink = submoduleMode.Match(metadata)
			if files[i].Gitlink {
				files[i].Unreviewable = "submodule revision"
			}
			files[i].Patch = string(part)
			files[i].Hunks = parseHunks(files[i].Patch)
		}
	}
	return files, nil
}

func parseNames(data []byte) ([]File, error) {
	if len(data) == 0 {
		return nil, nil
	}
	tokens := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	files := make([]File, 0, len(tokens)/2)
	for i := 0; i < len(tokens); {
		if i+1 >= len(tokens) || len(tokens[i]) == 0 || len(tokens[i+1]) == 0 {
			return nil, fmt.Errorf("malformed Git name-status entry")
		}
		status, path := tokens[i][0], tokens[i+1]
		file := File{Path: path, PreviousPath: path, Status: status}
		i += 2
		if status == 'R' || status == 'C' {
			if i >= len(tokens) || len(tokens[i]) == 0 {
				return nil, fmt.Errorf("missing Git rename destination")
			}
			file.Path = tokens[i]
			i++
		}
		files = append(files, file)
	}
	return files, nil
}

func splitPatch(patch []byte) [][]byte {
	var parts [][]byte
	if !bytes.HasPrefix(patch, []byte("diff --git ")) {
		return parts
	}
	for {
		next := bytes.Index(patch, []byte("\ndiff --git "))
		if next < 0 {
			return append(parts, patch)
		}
		parts = append(parts, patch[:next+1])
		patch = patch[next+1:]
	}
}

func parseHunks(patch string) []Hunk {
	var hunks []Hunk
	var oldLine, newLine int
	for _, line := range strings.Split(patch, "\n") {
		if match := hunkHeader.FindStringSubmatch(line); match != nil {
			oldLine, _ = strconv.Atoi(match[1])
			newLine, _ = strconv.Atoi(match[3])
			count := 1
			if match[4] != "" {
				count, _ = strconv.Atoi(match[4])
			}
			hunks = append(hunks, Hunk{OldStart: oldLine, NewStart: newLine, NewCount: count})
			continue
		}
		if len(hunks) == 0 || len(line) == 0 {
			continue
		}
		hunk := &hunks[len(hunks)-1]
		switch line[0] {
		case ' ':
			text := strings.TrimSuffix(line[1:], "\r")
			hunk.Context = append(hunk.Context, Change{Side: Old, Number: oldLine, Text: text}, Change{Side: New, Number: newLine, Text: text})
			oldLine++
			newLine++
		case '+':
			hunk.Changed = append(hunk.Changed, Change{Side: New, Number: newLine, Text: strings.TrimSuffix(line[1:], "\r")})
			newLine++
		case '-':
			hunk.Changed = append(hunk.Changed, Change{Side: Old, Number: oldLine, Text: strings.TrimSuffix(line[1:], "\r")})
			oldLine++
		}
	}
	return hunks
}
