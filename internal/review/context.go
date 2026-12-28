package review

import (
	"embed"
	"path"
	"strconv"
	"strings"

	"github.com/RISE-X-Lab/FlashCodeReview/internal/repository"
)

//go:embed rules/*.md
var rules embed.FS

type relatedFile struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
}

func summarizeChanges(files []repository.File, assigned map[string]bool) []relatedFile {
	const pathBudget = 3500
	var result []relatedFile
	used := 0
	for _, file := range files {
		if assigned[file.Path] {
			continue
		}
		used += len(file.Path) + 45
		if used > pathBudget {
			break
		}
		change := relatedFile{Path: file.Path}
		for _, hunk := range file.Hunks {
			for _, line := range hunk.Changed {
				if line.Side == repository.New {
					change.Added++
				} else {
					change.Removed++
				}
			}
		}
		result = append(result, change)
	}
	return result
}

func languageChecks(files []repository.File) string {
	catalog := "default"
	for _, file := range files {
		if name := ruleName(file.Path); name != "" {
			catalog = name
			break
		}
	}
	checks, _ := rules.ReadFile("rules/" + catalog + ".md")
	return "\n\nUse these language checks to guide inspection of the changed code. Skip purely cosmetic suggestions.\n" + string(checks)
}

func ruleName(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".c":
		return "c"
	case ".cc", ".cpp", ".cxx", ".h", ".hpp":
		return "cpp"
	case ".cs":
		return "csharp"
	case ".go":
		return "go"
	case ".java":
		return "java"
	case ".json":
		return "json"
	case ".py", ".pyi":
		return "python"
	case ".rs":
		return "rust"
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs":
		return "ts_js_tsx_jsx"
	}
	return ""
}

type lineHint int

// A reported line is advisory. The source quote determines the final anchor.
func (line *lineHint) UnmarshalJSON(data []byte) error {
	n, err := strconv.Atoi(strings.Trim(string(data), `"`))
	if err == nil && n >= 0 && n <= 10_000_000 {
		*line = lineHint(n)
	}
	return nil
}
