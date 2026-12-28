package repository

import (
	"bufio"
	"strings"
	"testing"
)

func TestEvidenceLineMatchesOCRTruncation(t *testing.T) {
	long := strings.Repeat("a", 2047) + "你好" + strings.Repeat("b", 4096-2053-1)
	input := bufio.NewReader(strings.NewReader(long + "\r\nshort\n"))
	prefix, count, eof, err := readSourceLine(input)
	if err != nil || eof || count != len(long) {
		t.Fatalf("first line length %d, eof %v, error %v", count, eof, err)
	}
	line, err := renderSourceLine(prefix, count)
	if err != nil || !strings.HasPrefix(line, strings.Repeat("a", 2047)+" …[line truncated, ") {
		t.Fatalf("line truncation did not preserve the UTF-8 boundary: %v", err)
	}
	prefix, count, eof, err = readSourceLine(input)
	if err != nil || eof || count != 5 || string(prefix) != "short" {
		t.Fatalf("second line %q, length %d, eof %v, error %v", prefix, count, eof, err)
	}
}
