package v2

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/RISE-X-Lab/FlashCodeReview/internal/model"
	"github.com/RISE-X-Lab/FlashCodeReview/internal/ocrfiles"
	"github.com/RISE-X-Lab/FlashCodeReview/internal/repository"
)

//go:embed postprocess/*.py
var synthesisScripts embed.FS

// AdditionalReviewTrace records evidence used during PR-level synthesis.
type AdditionalReviewTrace struct {
	EvidenceTrace
	AssignedFiles []string `json:"assigned_files"`
}

type synthesisResult struct {
	Findings                 []Finding               `json:"comments"`
	Stages                   map[string]Stage        `json:"stages"`
	Warnings                 []string                `json:"warnings"`
	AdditionalReviewEvidence []AdditionalReviewTrace `json:"supplemental_evidence_trace"`
}

type synthesisRead struct {
	Mode    string          `json:"mode"`
	Side    repository.Side `json:"side"`
	Path    string          `json:"path"`
	Lines   int             `json:"lines"`
	Symbols []string        `json:"symbols"`
}

type workerRequest struct {
	ID        int              `json:"id"`
	Git       *synthesisRead   `json:"git"`
	Prompt    string           `json:"prompt"`
	Data      string           `json:"data"`
	MaxTokens int              `json:"max_tokens"`
	Report    *synthesisResult `json:"report"`
}

type workerReply struct {
	ID           int               `json:"id"`
	Source       *string           `json:"source,omitempty"`
	Matches      *[]repository.Hit `json:"matches,omitempty"`
	Text         string            `json:"text,omitempty"`
	FinishReason string            `json:"finish_reason,omitempty"`
	Usage        *model.Usage      `json:"usage,omitempty"`
	Error        bool              `json:"error,omitempty"`
}

func prepareSynthesisWorker(ctx context.Context) (string, error) {
	python, err := exec.LookPath("python3")
	if err != nil {
		return "", errors.New("FlashCodeReview requires Python 3.10 or later on PATH")
	}
	version := exec.CommandContext(ctx, python, "-I", "-S", "-c", "import sys; sys.exit(sys.version_info < (3, 10))")
	version.Env = []string{}
	if err := version.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("FlashCodeReview requires a working Python 3.10 or later: %w", err)
	}
	return python, nil
}

func readSynthesisEvidence(ctx context.Context, repo *repository.Snapshot, id int, input *synthesisRead) workerReply {
	reply := workerReply{ID: id}
	if input.Mode == "search" {
		matches, err := repo.ReviewMatches(ctx, input.Symbols)
		reply.Matches, reply.Error = &matches, err != nil
		return reply
	}
	var source string
	var err error
	if input.Mode == "source" {
		if ocrfiles.IsSecretPath(input.Path) {
			return workerReply{ID: id, Error: true}
		}
		source, err = repo.Source(ctx, input.Side, input.Path)
	} else {
		source, err = repo.EvidenceDiff(ctx, input.Mode, input.Path, input.Lines)
	}
	reply.Source, reply.Error = &source, err != nil
	return reply
}

func (r *reviewRun) synthesizePR(ctx context.Context, python string, task string, report *Report) (*synthesisResult, error) {
	folder, err := os.MkdirTemp("", "flashreview-")
	if err != nil {
		return nil, fmt.Errorf("create PR synthesis worker directory: %w", err)
	}
	defer os.RemoveAll(folder)
	modules, err := synthesisScripts.ReadDir("postprocess")
	if err != nil {
		return nil, err
	}
	for _, module := range modules {
		data, err := synthesisScripts.ReadFile("postprocess/" + module.Name())
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(folder, module.Name()), data, 0o600); err != nil {
			return nil, err
		}
	}
	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	const bootstrap = `import runpy, sys; sys.path.insert(0, sys.argv[1]); runpy.run_module('main', run_name='__main__')`
	worker := exec.CommandContext(childCtx, python, "-I", "-S", "-B", "-X", "utf8", "-c", bootstrap, folder)
	worker.Env = []string{}
	worker.WaitDelay = 5 * time.Second
	input, err := worker.StdinPipe()
	if err != nil {
		return nil, err
	}
	defer input.Close()
	output, err := worker.StdoutPipe()
	if err != nil {
		return nil, err
	}
	defer output.Close()
	if err := worker.Start(); err != nil {
		return nil, err
	}
	welcome := struct {
		Report  *Report `json:"report"`
		Task    string  `json:"task"`
		Workers int     `json:"workers"`
		Trace   bool    `json:"trace"`
	}{report, task, min(2, r.options.Concurrency), r.options.TraceEvidence}
	encoder := json.NewEncoder(input)
	if err := encoder.Encode(welcome); err != nil {
		cancel()
		_ = worker.Wait()
		return nil, err
	}
	result, protocolErr := r.serveSynthesisWorker(childCtx, cancel, json.NewDecoder(output), encoder)
	_ = input.Close()
	if protocolErr != nil {
		cancel()
	}
	if err := worker.Wait(); err != nil {
		return nil, fmt.Errorf("PR synthesis worker: %w", err)
	}
	return result, protocolErr
}

func (r *reviewRun) serveSynthesisWorker(ctx context.Context, cancel context.CancelFunc, input *json.Decoder, output *json.Encoder) (*synthesisResult, error) {
	slots := make(chan struct{}, r.options.Concurrency)
	var send sync.Mutex
	var inflight sync.WaitGroup
	defer inflight.Wait()
	for {
		var request workerRequest
		if err := input.Decode(&request); err != nil {
			cancel()
			if errors.Is(err, io.EOF) {
				err = errors.New("PR synthesis worker did not return a report")
			}
			return nil, err
		}
		if request.Report != nil {
			return request.Report, nil
		}
		inflight.Add(1)
		go func() {
			defer inflight.Done()
			var reply workerReply
			if request.Git != nil {
				reply = readSynthesisEvidence(ctx, r.repo, request.ID, request.Git)
			} else {
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
					return
				}
				temperature := 0.0
				messages := []Message{{Role: "system", Content: request.Prompt}, {Role: "user", Content: request.Data}}
				response, err := r.provider.Chat(ctx, ChatRequest{Messages: messages, JSON: true,
					MaxOutputTokens: min(request.MaxTokens, r.options.MaxOutputTokens), Temperature: &temperature})
				<-slots
				reply = workerReply{ID: request.ID, Text: response.Text, FinishReason: response.FinishReason,
					Usage: response.Usage, Error: err != nil || response.ChoiceCount != 1}
			}
			send.Lock()
			defer send.Unlock()
			if err := output.Encode(reply); err != nil {
				cancel()
			}
		}()
	}
}
