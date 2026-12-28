package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/RISE-X-Lab/FlashCodeReview/internal/model"
	"github.com/RISE-X-Lab/FlashCodeReview/internal/repository"
	"github.com/RISE-X-Lab/FlashCodeReview/internal/review"
	v2 "github.com/RISE-X-Lab/FlashCodeReview/review/v2"
)

const defaultEndpoint = "https://api.deepseek.com/v1"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	case "version", "--version":
		fmt.Fprintln(stdout, version())
		return 0
	case "review":
		return runReview(ctx, args[1:], stdout, stderr)
	case "select-comments":
		if len(args) == 1 {
			return runSelection(os.Stdin, stdout, stderr)
		}
		fmt.Fprintln(stderr, "Usage: flashreview select-comments < pools.json")
		return 2
	default:
		fmt.Fprintf(stderr, "flashreview: unknown command %q\n", args[0])
		usage(stderr)
		return 2
	}
}

func usage(out io.Writer) {
	fmt.Fprintln(out, "Usage: flashreview review --from BASE [--to HEAD] [options]")
	fmt.Fprintln(out, "Run flashreview review --help for options, or flashreview version for build information.")
}

func runReview(parent context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("flashreview review", flag.ContinueOnError)
	flags.SetOutput(stderr)
	repoPath := flags.String("repo", ".", "path to a local Git repository")
	base := flags.String("from", "", "base branch or commit (required)")
	head := flags.String("to", "HEAD", "head branch or commit")
	contextText := flags.String("context", "", "explicit task requirements or PR description")
	contextFile := flags.String("context-file", "", "read task requirements from a UTF-8 file")
	scopeFile := flags.String("scope-file", "", "JSON array of exact changed paths to review")
	method := flags.String("method", "fcr", "review method: fcr or legacy")
	profile := flags.String("profile", env("FLASHREVIEW_PROFILE", ""), "fcr runs FlashCodeReview (General Agent), fcr-sa runs FlashCodeReview (w/ SA) with both agents (default)")
	includeCandidates := flags.Bool("include-candidates", false, "include anchored findings before PR-level synthesis (JSON only)")
	traceEvidence := flags.Bool("trace-evidence", false, "record the source lines used as evidence by review stage (JSON only)")
	format := flags.String("format", "text", "output format: text or json")
	endpoint := flags.String("base-url", env("FLASHREVIEW_BASE_URL", defaultEndpoint), "chat-completions API base URL")
	name := flags.String("model", env("FLASHREVIEW_MODEL", "deepseek-flash"), "API model")
	concurrency := flags.Int("concurrency", 8, "maximum concurrent review requests")
	followUpBatches := flags.Int("follow-up-batches", 1, "follow-up retrieval batches per agent per change group (1 for FlashCodeReview, 0–3 for legacy)")
	outputTokens := flags.Int("max-output-tokens", 16384, "review completion token limit")
	timeout := flags.Duration("timeout", 30*time.Minute, "maximum time for the whole review")
	requestTimeout := flags.Duration("request-timeout", 5*time.Minute, "maximum time for one model request")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || *base == "" || (*format != "text" && *format != "json") || *timeout <= 0 ||
		(*contextFile != "" && *contextText != "") || *concurrency < 1 || *concurrency > 32 ||
		*followUpBatches < 0 || *followUpBatches > 3 || *outputTokens < 1 || *outputTokens > 16384 ||
		(*method != "fcr" && *method != "legacy") || (*traceEvidence && (*method != "fcr" || *format != "json")) ||
		(*includeCandidates && (*method != "fcr" || *format != "json")) {
		fmt.Fprintln(stderr, "flashreview: missing --from, incompatible options, or an option outside its supported range")
		return 2
	}
	useFCR := *method != "legacy"
	var reviewProfile v2.Profile
	if useFCR {
		selected, err := v2.ParseProfile(*profile)
		if err != nil {
			fmt.Fprintln(stderr, "flashreview:", err)
			return 2
		}
		reviewProfile = selected
	} else {
		var explicitProfile bool
		flags.Visit(func(f *flag.Flag) { explicitProfile = explicitProfile || f.Name == "profile" })
		if explicitProfile {
			fmt.Fprintln(stderr, "flashreview: --profile requires --method fcr")
			return 2
		}
	}
	if useFCR && *followUpBatches != 1 {
		fmt.Fprintf(stderr, "flashreview: %s allows one follow-up batch per agent per change group\n", *method)
		return 2
	}
	task, err := contextInput(*contextText, *contextFile)
	if err != nil {
		fmt.Fprintf(stderr, "flashreview: %v\n", err)
		return 2
	}
	paths, err := scopeInput(*scopeFile)
	if err != nil {
		fmt.Fprintf(stderr, "flashreview: %v\n", err)
		return 2
	}
	client, err := model.New(*endpoint, *name, apiKey(*endpoint), *requestTimeout)
	if err != nil {
		fmt.Fprintf(stderr, "flashreview: %v\n", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(parent, *timeout)
	defer cancel()
	var status string
	var report any
	var printText func(io.Writer) error
	if useFCR {
		var scope []string
		if paths != nil {
			scope = make([]string, 0, len(paths))
			for path := range paths {
				scope = append(scope, path)
			}
		}
		result, reviewErr := v2.Review(ctx, v2.Request{
			Repository: *repoPath, Base: *base, Head: *head, TaskContext: task, Paths: scope,
		}, client, v2.Options{
			Concurrency: *concurrency, MaxOutputTokens: *outputTokens,
			Profile: reviewProfile, IncludeCandidates: *includeCandidates, TraceEvidence: *traceEvidence,
		})
		if reviewErr != nil {
			fmt.Fprintf(stderr, "flashreview: %v\n", reviewErr)
			return 1
		}
		status, report = result.Status, result
		printText = func(out io.Writer) error { return printFlashCodeReviewReport(out, result) }
	} else {
		repo, err := repository.Open(ctx, *repoPath, *base, *head)
		if err != nil {
			fmt.Fprintf(stderr, "flashreview: %v\n", err)
			return 1
		}
		result, err := review.Run(ctx, repo, client, review.Options{
			Context: task, Paths: paths, Concurrency: *concurrency, SupplementBatches: *followUpBatches, MaxOutputTokens: *outputTokens,
		})
		if err != nil {
			fmt.Fprintf(stderr, "flashreview: %v\n", err)
			return 1
		}
		status, report = result.Status, result
		printText = func(out io.Writer) error { return printReport(out, result) }
	}
	if *format == "json" {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(report)
	} else {
		err = printText(stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "flashreview: write output: %v\n", err)
		return 1
	}
	if status != review.Complete {
		return 3
	}
	return 0
}

func scopeInput(path string) (map[string]bool, error) {
	if path == "" {
		return nil, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const limit = 512 << 10
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	var names []string
	if len(data) > limit || json.Unmarshal(data, &names) != nil || names == nil {
		return nil, errors.New("scope file must be a JSON array of paths and at most 512 KiB")
	}
	paths := make(map[string]bool, len(names))
	for _, name := range names {
		if !repository.ValidPath(name) || paths[name] {
			return nil, fmt.Errorf("invalid or repeated scope path %q", name)
		}
		paths[name] = true
	}
	return paths, nil
}

func contextInput(text, path string) (string, error) {
	if path != "" {
		file, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, review.MaxContextBytes+1))
		if err != nil {
			return "", err
		}
		text = string(data)
	}
	if len(text) > review.MaxContextBytes || !utf8.ValidString(text) {
		return "", errors.New("task context must be UTF-8 and at most 16 KiB")
	}
	return text, nil
}

func printReport(out io.Writer, report *review.Report) error {
	var text strings.Builder
	fmt.Fprintf(&text, "Review %s. %d finding(s), %d changed file(s), %d group(s).\n",
		report.Status, len(report.Comments), len(report.Coverage), len(report.Groups))
	for _, finding := range report.Comments {
		fmt.Fprintf(&text, "\n%q:%d (%s)\n%s\n", finding.Path, finding.StartLine, finding.Side, finding.Content)
	}
	for _, file := range report.Coverage {
		if file.Status != review.Complete {
			fmt.Fprintf(&text, "\n%s %q. %s.\n", file.Status, file.Path, file.Reason)
		}
	}
	for _, warning := range report.Warnings {
		fmt.Fprintf(&text, "\n%s\n", warning)
	}
	_, err := io.WriteString(out, text.String())
	return err
}

func printFlashCodeReviewReport(out io.Writer, report *v2.Report) error {
	var text strings.Builder
	fmt.Fprintf(&text, "Review %s. %d finding(s), %d changed file(s), %d change group(s).\n",
		report.Status, len(report.Findings), len(report.Coverage), len(report.Groups))
	for _, finding := range report.Findings {
		fmt.Fprintf(&text, "\n%q:%d (%s)\n%s\n", finding.Path, finding.StartLine, finding.Side, finding.Content)
	}
	for _, file := range report.Coverage {
		if file.Status != v2.Complete {
			fmt.Fprintf(&text, "\n%s %q. %s.\n", file.Status, file.Path, file.Reason)
		}
	}
	for _, warning := range report.Warnings {
		fmt.Fprintf(&text, "\n%s\n", warning)
	}
	_, err := io.WriteString(out, text.String())
	return err
}

func apiKey(endpoint string) string {
	if key := strings.TrimSpace(os.Getenv("FLASHREVIEW_API_KEY")); key != "" {
		return key
	}
	parsed, err := url.Parse(endpoint)
	if err == nil && parsed.Scheme == "https" && strings.EqualFold(parsed.Hostname(), "api.deepseek.com") && parsed.Port() == "" {
		return strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY"))
	}
	return ""
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func version() string {
	label := "flashreview dev"
	if build, ok := debug.ReadBuildInfo(); ok {
		if build.Main.Version != "" && build.Main.Version != "(devel)" {
			label = "flashreview " + build.Main.Version
		}
		for _, setting := range build.Settings {
			if setting.Key == "vcs.revision" {
				label += " " + setting.Value[:min(12, len(setting.Value))]
			}
		}
	}
	return label
}
