// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors
// Adapted from OpenCodeReview internal/diff/git.go; see third_party/opencodereview/NOTICE.

package ocrfiles

import (
	"path"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

var providerDirIgnoreDirs = []string{
	".idea/",
	".vscode/",
	".svn/",
	".git/",
	"vendor/",
	"node_modules/",
	"target/",
	".happypack/",
	".cachefile/",
	"_packages/",
	"rpm/",
}

// ProviderExcluded evaluates the directory rules and root ignore patterns.
func ProviderExcluded(relPath string, gitignorePatterns []string) bool {
	for _, prefix := range providerDirIgnoreDirs {
		if strings.HasPrefix(relPath, prefix) {
			return true
		}
	}

	excluded := false
	for _, pat := range gitignorePatterns {
		pat = strings.TrimSpace(pat)
		if pat == "" || strings.HasPrefix(pat, "#") {
			continue
		}
		body, negated := strings.CutPrefix(pat, "!")
		if body == "" {
			continue
		}

		// Directory-only patterns (trailing "/") apply to directories, never to
		// files. Git uses a negated one such as `!*/` to keep descending into
		// subdirectories, not to re-admit the files inside them — honouring it
		// here would readmit everything below the root.
		if negated && strings.HasSuffix(body, "/") {
			continue
		}

		if matchGitignoreBody(relPath, body) {
			excluded = !negated
		}
	}
	return excluded
}

// matchGitignoreBody reports whether relPath matches a single pattern body —
// the pattern with any leading "!" already stripped.
func matchGitignoreBody(relPath, body string) bool {
	// Directory-only patterns (trailing /)
	if pattern, ok := strings.CutSuffix(body, "/"); ok {
		return matchGitignoreDirectory(relPath, pattern)
	}

	// A leading "/" anchors the pattern to the repository root rather than
	// making it a path pattern; "/.golangci.yml" addresses the root file.
	anchored := false
	if trimmed, ok := strings.CutPrefix(body, "/"); ok {
		body, anchored = trimmed, true
	}

	// "**" is not expressible with path.Match, so patterns containing it go
	// through doublestar, which implements gitignore's globstar semantics.
	if strings.Contains(body, "**") {
		matched, err := doublestar.Match(body, relPath)
		return err == nil && matched
	}

	// Patterns without / match basename — unless anchored, where the pattern
	// addresses that name at the root only.
	if !strings.Contains(body, "/") {
		target := path.Base(relPath)
		if anchored {
			target = relPath
		}
		matched, _ := path.Match(body, target)
		return matched
	}

	// Patterns with / match against the full relative path
	if matched, _ := path.Match(body, relPath); matched {
		return true
	}
	// Also try matching against suffix of path, but not for anchored patterns:
	// "/docs/api.md" names one file, not any path ending that way.
	//
	// The leading "/" makes the suffix start on a path component: without it
	// "src/main.go" also matches "othersrc/main.go", because the tail of
	// "othersrc" completes the pattern.
	if !anchored && strings.HasSuffix(relPath, "/"+body) {
		return true
	}

	return false
}

func matchGitignoreDirectory(relPath, pattern string) bool {
	pattern, anchored := strings.CutPrefix(pattern, "/")
	if pattern == "" {
		return false
	}

	lastSlash := strings.LastIndex(relPath, "/")
	if lastSlash < 0 {
		return false
	}

	components := strings.Split(relPath[:lastSlash], "/")
	// Slash-containing patterns are relative to the .gitignore location;
	// slashless patterns match a directory name at any depth.
	matchFullPath := anchored || strings.Contains(pattern, "/")
	for i, component := range components {
		candidate := component
		if matchFullPath {
			candidate = strings.Join(components[:i+1], "/")
		}
		matched, err := doublestar.Match(pattern, candidate)
		if err == nil && matched {
			return true
		}
	}
	return false
}
