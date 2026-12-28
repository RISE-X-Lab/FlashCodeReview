package main

import (
	"encoding/json"
	"fmt"
	"io"

	v2 "github.com/RISE-X-Lab/FlashCodeReview/review/v2"
)

func runSelection(in io.Reader, out, stderr io.Writer) int {
	const maxInputBytes = 32 << 20
	input, err := io.ReadAll(io.LimitReader(in, maxInputBytes+1))
	if err != nil {
		fmt.Fprintf(stderr, "flashreview: read review candidates: %v\n", err)
		return 1
	}
	var pools [][]v2.Finding
	if len(input) > maxInputBytes || json.Unmarshal(input, &pools) != nil || pools == nil {
		fmt.Fprintln(stderr, "flashreview: expected a JSON array of review candidate pools of at most 32 MiB")
		return 2
	}
	if err := json.NewEncoder(out).Encode(v2.SelectComments(pools)); err != nil {
		fmt.Fprintf(stderr, "flashreview: write selected comments: %v\n", err)
		return 1
	}
	return 0
}
