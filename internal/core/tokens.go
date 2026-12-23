package core

import (
	"sync"

	"github.com/tiktoken-go/tokenizer/codec"
)

// cl100k loads the embedded cl100k_base vocabulary on first use. No file or network
// access is involved.
var cl100k = sync.OnceValue(codec.NewCl100kBase)

// CountTokens returns the number of cl100k_base tokens in s, encoded as ordinary text
// (special-token strings count as plain text, like tiktoken's encode_ordinary).
func CountTokens(s string) int {
	n, err := cl100k().Count(s)
	if err != nil {
		return len(s) // every cl100k token spans at least one byte, so this never undercounts
	}
	return n
}
