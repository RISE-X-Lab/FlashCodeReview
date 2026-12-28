package repository

import (
	"context"
	"io"
)

func (s *Snapshot) stream(ctx context.Context, consume func(io.Reader) (bool, error), args ...string) error {
	release, err := s.acquireGit(ctx)
	if err != nil {
		return err
	}
	defer release()
	cmd := s.gitCommand(ctx, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer stdout.Close()
	stderr := &boundedBuffer{limit: 4096}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stop()
	finished, readErr := consume(stdout)
	if finished || readErr != nil {
		// A bounded reader can stop once it has the required prefix.
		_ = stdout.Close()
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	if readErr != nil {
		return readErr
	}
	if finished {
		return nil
	}
	return checkGitExit(args[0], waitErr, stderr.String())
}
