package v2

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/RISE-X-Lab/FlashCodeReview/internal/ocrfiles"
	"github.com/RISE-X-Lab/FlashCodeReview/internal/repository"
)

type change struct {
	path, previous, patch, source string
	status                        byte
	hunks                         []hunk
	added, deleted, tokens        int
}

func (r *reviewRun) selectChanges(ctx context.Context, files []repository.File, scope []string, report *Report) (selected, retained []change) {
	requested := make(map[string]bool, len(scope))
	for _, name := range scope {
		requested[name] = true
	}
	ignore, _ := r.repo.Lines(ctx, repository.New, ".gitignore")
	for i, file := range files {
		metadata := Coverage{Path: file.Path, Status: Skipped}
		excluded := selectionReason(file, scope != nil, requested[file.Path], ignore)
		if excluded != "" {
			metadata.Reason = excluded
			report.Coverage = append(report.Coverage, metadata)
			continue
		}
		d := reviewChange(file, i == len(files)-1)
		switch {
		case d.status == 'D':
			metadata.Reason = "deleted file"
			retained = append(retained, d)
		case d.tokens > r.promptLimit:
			metadata.Reason = "diff exceeds the review prompt budget"
			metadata.Status = Partial
			report.Status = Partial
		default:
			if !file.Gitlink {
				d.source, _ = r.repo.Source(ctx, repository.New, file.Path)
			}
			selected = append(selected, d)
			retained = append(retained, d)
			metadata.Status = Partial
		}
		report.Coverage = append(report.Coverage, metadata)
	}
	return selected, retained
}

func selectionReason(file repository.File, scoped, requested bool, ignore []string) string {
	name := file.Path
	switch {
	case file.Unreviewable != "" && !file.Gitlink:
		return file.Unreviewable
	case ocrfiles.IsSecretPath(name) || ocrfiles.IsSecretPath(file.PreviousPath):
		return "credential-bearing path"
	case scoped && !requested:
		return "outside the requested path scope"
	case ocrfiles.ProviderExcluded(name, ignore):
		return "excluded by repository path policy"
	case scoped:
		return ""
	}
	base := path.Base(name)
	if dot := strings.LastIndexByte(base, '.'); dot > 0 && !ocrfiles.IsAllowedExt(base[dot:]) {
		return "unsupported file extension"
	}
	if ocrfiles.IsExcludedPath(name) {
		return "excluded by default path rules"
	}
	return ""
}

func reviewChange(file repository.File, last bool) change {
	d := change{path: file.Path, previous: file.PreviousPath, status: file.Status}
	for _, h := range file.Hunks {
		for _, line := range h.Changed {
			if line.Side == repository.New {
				d.added++
			} else {
				d.deleted++
			}
		}
	}
	// OCR kept the unified patch headers except the index line with Git IDs.
	lines := strings.Split(file.Patch, "\n")
	if !last && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	inHunk := false
	kept := lines[:0]
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		inHunk = inHunk || strings.HasPrefix(line, "@@")
		if inHunk || !strings.HasPrefix(line, "index ") {
			kept = append(kept, line)
		}
	}
	d.patch = strings.Join(kept, "\n")
	d.tokens = countTokens(d.patch)
	d.hunks = parseHunks(d.patch)
	return d
}

func formatChange(d change) string {
	status := "MODIFIED"
	switch d.status {
	case 'A':
		status = "ADDED"
	case 'D':
		status = "DELETED"
	case 'R':
		status = "RENAMED"
	}
	return fmt.Sprintf("%s   %s (+%d/-%d)", status, d.path, d.added, d.deleted)
}
