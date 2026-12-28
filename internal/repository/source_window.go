// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors
// Adapts line collection and truncation from OpenCodeReview's file reader.

package repository

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

const sourceLineLimit = 2048

// SourceWindow reads a bounded line range, retaining the original final empty
// line after a trailing LF. It keeps the byte count of any truncated line so
// the review prompt can distinguish an excerpt from complete code.
func (s *Snapshot) SourceWindow(ctx context.Context, side Side, path string, start, end int) ([]string, error) {
	spec, err := s.sourceObject(side, path)
	if err != nil {
		return nil, err
	}
	var lines []string
	err = s.stream(ctx, func(reader io.Reader) (bool, error) {
		input := bufio.NewReader(reader)
		for number := 1; number <= end; number++ {
			line, count, eof, err := readSourceLine(input)
			if err != nil {
				return false, err
			}
			if number >= start && (count > 0 || !eof || number > 1) {
				text, err := renderSourceLine(line, count)
				if err != nil {
					return false, err
				}
				lines = append(lines, text)
			}
			if eof {
				return false, nil
			}
		}
		return true, nil
	}, "cat-file", "blob", spec)
	return lines, err
}

// Capture the line's prefix and length without retaining a generated file's
// arbitrarily long tail. Keep four extra bytes to check a possible UTF-8 cut.
func readSourceLine(reader *bufio.Reader) (prefix []byte, count int, eof bool, err error) {
	var previous, last byte
	for {
		part, readErr := reader.ReadSlice('\n')
		switch len(part) {
		case 0:
		case 1:
			previous, last = last, part[0]
		default:
			previous, last = part[len(part)-2], part[len(part)-1]
		}
		if room := sourceLineLimit + utf8.UTFMax - len(prefix); room > 0 {
			prefix = append(prefix, part[:min(room, len(part))]...)
		}
		count += len(part)
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, 0, false, readErr
		}
		if last == '\n' {
			count--
			last = previous
		}
		if count > 0 && last == '\r' {
			count--
		}
		return prefix[:min(count, len(prefix))], count, errors.Is(readErr, io.EOF), nil
	}
}

func renderSourceLine(prefix []byte, count int) (string, error) {
	if bytes.IndexByte(prefix, 0) >= 0 {
		return "", errors.New("source is binary")
	}
	cut := min(count, sourceLineLimit)
	for cut > 0 && cut < len(prefix) && !utf8.RuneStart(prefix[cut]) {
		cut--
	}
	value := prefix[:cut]
	if (cut == 0 && count > 0) || !utf8.Valid(value) {
		return "", errors.New("source is not UTF-8")
	}
	if count > cut {
		return fmt.Sprintf("%s …[line truncated, %d more bytes omitted]", value, count-cut), nil
	}
	return string(value), nil
}
