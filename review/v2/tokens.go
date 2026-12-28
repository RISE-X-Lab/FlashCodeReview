package v2

import (
	"bufio"
	_ "embed"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"sync"

	tiktoken "github.com/pkoukk/tiktoken-go"
)

//go:embed assets/cl100k_base.tiktoken
var tokenRanks string

// Build a private CL100K encoder so a caller's tokenizer and network settings
// are independent of the review library.
var loadTokenizer = sync.OnceValues(func() (*tiktoken.Tiktoken, error) {
	ranks := make(map[string]int, 100256)
	scanner := bufio.NewScanner(strings.NewReader(tokenRanks))
	for scanner.Scan() {
		word, rank, ok := strings.Cut(scanner.Text(), " ")
		token, tokenErr := base64.StdEncoding.DecodeString(word)
		number, rankErr := strconv.Atoi(rank)
		if !ok || tokenErr != nil || rankErr != nil {
			return nil, fmt.Errorf("invalid embedded CL100K token rank")
		}
		ranks[string(token)] = number
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	// CL100K pattern from tiktoken-go's MIT-licensed encoding.go.
	const pattern = `(?i:'s|'t|'re|'ve|'m|'ll|'d)|[^\r\n\p{L}\p{N}]?\p{L}+|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n]*|\s*[\r\n]+|\s+(?!\S)|\s+`
	core, err := tiktoken.NewCoreBPE(ranks, nil, pattern)
	if err != nil {
		return nil, err
	}
	return tiktoken.NewTiktoken(core, nil, nil), nil
})

func countTokens(text string) int {
	if text == "" {
		return 0
	}
	encoder, err := loadTokenizer()
	if err != nil {
		return len(text) / 4
	}
	return len(encoder.EncodeOrdinary(text))
}
