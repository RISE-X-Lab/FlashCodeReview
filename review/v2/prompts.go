// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors
// Adapted prompt formatting and rule resolution; see third_party/opencodereview/NOTICE.

package v2

import (
	"embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/bmatcuk/doublestar/v4"
)

//go:embed assets/*.md assets/*.json assets/rule_docs/*.md
var assets embed.FS

func promptPair(name string, replacements ...string) []Message {
	replace := strings.NewReplacer(replacements...)
	return []Message{
		{Role: "system", Content: replace.Replace(asset("assets/" + name + "_system.md"))},
		{Role: "user", Content: replace.Replace(asset("assets/" + name + "_user.md"))},
	}
}

func asset(name string) string {
	data, err := assets.ReadFile(name)
	if err != nil {
		panic(err) // All names come from embedded, version-controlled assets.
	}
	return strings.TrimRight(string(data), "\r\n")
}

type ruleEntry struct {
	glob, text string
}

var builtinRules = sync.OnceValue(func() []ruleEntry {
	var config struct {
		Default string          `json:"default_rule"`
		Rules   json.RawMessage `json:"path_rule_map"`
	}
	if err := json.Unmarshal([]byte(asset("assets/system_rules.json")), &config); err != nil {
		panic(err)
	}
	decode := json.NewDecoder(strings.NewReader(string(config.Rules)))
	if _, err := decode.Token(); err != nil {
		panic(err)
	}
	var entries []ruleEntry
	for decode.More() {
		pattern, err := decode.Token()
		if err != nil {
			panic(err)
		}
		var name string
		if err := decode.Decode(&name); err != nil {
			panic(err)
		}
		entries = append(entries, ruleEntry{strings.ToLower(pattern.(string)), asset("assets/rule_docs/" + name)})
	}
	return append(entries, ruleEntry{"**", asset("assets/rule_docs/" + config.Default)})
})

func resolveRule(file change, custom map[string]string) string {
	if text, ok := custom[file.path]; ok {
		return text
	}
	name := strings.ToLower(file.path)
	if strings.HasSuffix(name, ".m") {
		first, _, _ := strings.Cut(strings.TrimSpace(file.source), "\n")
		for _, prefix := range []string{"#import", "#include", "#pragma", "#if", "#define", "@import",
			"@interface", "@implementation", "@class", "@protocol", "//", "/*"} {
			if strings.HasPrefix(first, prefix) {
				return asset("assets/rule_docs/objc.md")
			}
		}
	}
	for _, rule := range builtinRules() {
		if doublestar.MatchUnvalidated(rule.glob, name) {
			return rule.text
		}
	}
	return ""
}

func groupRules(diffs []change, custom map[string]string) string {
	sorted := slices.Clone(diffs)
	slices.SortStableFunc(sorted, func(a, b change) int { return strings.Compare(a.path, b.path) })
	type block struct {
		text  string
		paths []string
	}
	var blocks []block
	index := make(map[string]int)
	for _, d := range sorted {
		text := resolveRule(d, custom)
		if text == "" {
			continue
		}
		if i, ok := index[text]; ok {
			blocks[i].paths = append(blocks[i].paths, d.path)
			continue
		}
		index[text] = len(blocks)
		blocks = append(blocks, block{text, []string{d.path}})
	}
	switch len(blocks) {
	case 0:
		return ""
	case 1:
		return blocks[0].text
	}
	var parts []string
	for _, item := range blocks {
		parts = append(parts, fmt.Sprintf("<rules for=\"%s\">\n%s\n</rules>", strings.Join(item.paths, ", "), item.text))
	}
	return strings.Join(parts, "\n")
}

func changeGroupPrompt(group []change, all []change, paths []string, diff string, input Request) string {
	assigned, _ := json.Marshal(paths)
	excluded := make(map[string]bool, len(group))
	for _, d := range group {
		excluded[d.path] = true
		excluded[d.previous] = true
	}
	var other []string
	for _, d := range all {
		if !excluded[d.path] && !excluded[d.previous] {
			other = append(other, formatChange(d))
		}
	}
	return fmt.Sprintf("Assigned paths (use these exact names in checked_files): %s\n\n"+
		"<assigned_diff>\n%s\n</assigned_diff>\n\n<other_changed_files>\n%s\n</other_changed_files>\n\n"+
		"<review_rules>\n%s\n</review_rules>\n\n<requirement_background>\n%s\n</requirement_background>",
		assigned, diff, strings.Join(other, "\n"), groupRules(group, input.Rules), input.TaskContext)
}

func formatGroupDiff(diffs []change) string {
	var parts []string
	for _, d := range diffs {
		parts = append(parts, fmt.Sprintf("<file path=\"%s\">\n%s\n</file>", d.path, d.patch))
	}
	return strings.Join(parts, "\n\n")
}
