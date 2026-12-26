package core

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/LeonardoIz/cellar/internal/embeddings"
)

// ChunkingVersion names the passage format of ObjectChunks. Any change to its output
// for some input needs a new version, so a profile never mixes vectors of two formats.
const ChunkingVersion = "markdown-v1"

const (
	// passageTokens is the cl100k_base target of one passage including its header. It
	// leaves room for local models with 512-token windows, whose tokenizers count more.
	passageTokens = 384
	// maxPassageTokens caps the larger budgets tried when an object would otherwise
	// exceed MaxObjectPassages.
	maxPassageTokens = 8192
	// headingRunes bounds each heading in a passage header. The full heading line
	// stays in the content of its own section.
	headingRunes = 80
)

// Chunk is one passage of an object revision. Chunks are a pure function of the
// revision and ChunkingVersion, so the ordinal of a stored passage indexes the chunks
// of that revision again, and Content is the snippet to show for it.
type Chunk struct {
	Section string // heading path joined by " > ", or a field name; "" before the first heading
	Content string // passage text without the header
	Text    string // header with title, type and section, then Content: what is embedded
	tokens  int    // cl100k_base tokens of Content
}

// ObjectChunks splits an object revision into passages for embedding. Each Markdown
// section (a heading up to the next heading of any level) is one passage when it fits;
// otherwise each of its blocks (paragraphs, lists, fenced code) is one, and blocks
// that still do not fit are split at line, word and finally rune boundaries. Fields
// follow the body as sections named after them, in key order. Boundaries depend only
// on the section or block itself, so an edit changes the passages it touches and
// leaves the text, and so the cached vector, of every other passage as it was.
// Nothing but surrounding whitespace is dropped. An object that would need more than
// MaxObjectPassages passages is rechunked with larger budgets, packing adjacent
// passages together.
func ObjectChunks(typ, title, body string, fields map[string]string) ([]Chunk, error) {
	// Bound the header before splitting so even a single rune always fits.
	title = strings.TrimSpace(title)
	fields = textFields(fields) // a canvas is indexed through its derived body
	if typ == TypeNote {
		return nil, ErrNotFound
	}
	if err := validDraft(Draft{Type: typ, Title: title, Body: body, Fields: fields}); err != nil {
		return nil, err
	}
	secs := markdownSections(strings.ReplaceAll(body, "\r\n", "\n"))
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		secs = append(secs, mdSection{path: k, text: strings.ReplaceAll(fields[k], "\r\n", "\n")})
	}
	for budget := passageTokens; ; budget = min(budget*2, maxPassageTokens) {
		c := chunker{typ: typ, title: title, budget: budget, headers: map[string]int{}}
		for _, s := range secs {
			c.section(s)
		}
		if len(c.out) == 0 { // blank body and fields: the title alone is still searchable
			c.out = []Chunk{{Text: c.header("")}}
		}
		if len(c.out) > MaxObjectPassages {
			c.out = c.pack(c.out)
		}
		if len(c.out) <= MaxObjectPassages {
			return c.out, nil
		}
		if budget == maxPassageTokens {
			break
		}
	}
	return nil, fmt.Errorf("%w: object needs more than %d passages", ErrInvalid, MaxObjectPassages)
}

// passageFence follows code fences as ChunkingVersion fixes it: any line that starts with the
// three characters that opened a block closes it. Where that is not what fence finds, passages
// split elsewhere than sections do, but they hold the same text and nothing cites them.
type passageFence string

func (f *passageFence) in(line string) bool {
	t := strings.TrimSpace(line)
	switch {
	case *f != "":
		if strings.HasPrefix(t, string(*f)) {
			*f = ""
		}
	case strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~"):
		*f = passageFence(t[:3])
	default:
		return false
	}
	return true
}

func (f *passageFence) heading(line string) (int, string) {
	if f.in(line) {
		return 0, ""
	}
	return heading(strings.TrimSpace(line))
}

type mdSection struct {
	path string // heading path, already clipped
	text string // heading line and content
}

// markdownSections splits body at ATX headings outside code fences. Each section keeps
// its heading line, and its path names the enclosing headings.
func markdownSections(body string) []mdSection {
	type head struct {
		level int
		text  string
	}
	var stack []head
	var secs []mdSection
	cur := mdSection{}
	var code passageFence
	start := 0
	for i := 0; i <= len(body); {
		end := strings.IndexByte(body[i:], '\n')
		if end < 0 {
			end = len(body)
		} else {
			end += i
		}
		if l, text := code.heading(body[i:end]); l > 0 {
			cur.text = body[start:i]
			secs = append(secs, cur)
			for len(stack) > 0 && stack[len(stack)-1].level >= l {
				stack = stack[:len(stack)-1]
			}
			h, _ := clip(text, headingRunes)
			stack = append(stack, head{l, h})
			names := make([]string, len(stack))
			for k, s := range stack {
				names[k] = s.text
			}
			cur, start = mdSection{path: strings.Join(names, " > ")}, i
		}
		i = end + 1
	}
	cur.text = body[start:]
	return append(secs, cur)
}

type chunker struct {
	typ, title string
	budget     int
	out        []Chunk
	headers    map[string]int // header tokens by section path; many sections share one
}

func (c *chunker) header(path string) string {
	h := "Title: " + c.title + "\nType: " + c.typ + "\n"
	if path != "" {
		h += "Section: " + path + "\n"
	}
	return h + "\n"
}

// limits returns the content budget for a header: the token target minus the header,
// but never below a quarter of it, so a pathological header cannot stall splitting.
func (c *chunker) limits(header string) (tokens, bytes int) {
	n, ok := c.headers[header]
	if !ok {
		n = CountTokens(header)
		c.headers[header] = n
	}
	return max(c.budget-n, c.budget/4), embeddings.MaxTextBytes - len(header)
}

func (c *chunker) section(s mdSection) {
	content := strings.TrimSpace(s.text)
	if content == "" {
		return
	}
	header := c.header(s.path)
	maxTok, maxBytes := c.limits(header)
	if n, ok := fits(content, maxTok, maxBytes); ok {
		c.out = append(c.out, Chunk{s.path, content, header + content, n})
		return
	}
	blocks := markdownBlocks(content)
	// A heading line alone says little; it leads the section's first block instead.
	if l, _ := heading(blocks[0]); l > 0 && len(blocks) > 1 && !strings.Contains(blocks[0], "\n") {
		blocks = append([]string{blocks[0] + "\n\n" + blocks[1]}, blocks[2:]...)
	}
	for _, b := range blocks {
		c.split(s.path, header, b, maxTok, maxBytes)
	}
}

// split adds s as one passage if it fits, or halves it near a paragraph, line or word
// boundary and recurses. Any 96 bytes fit, since every token spans at least one byte,
// so recursion ends and each level tokenizes s once.
func (c *chunker) split(path, header, s string, maxTok, maxBytes int) {
	if s = strings.TrimSpace(s); s == "" {
		return
	}
	if n, ok := fits(s, maxTok, maxBytes); ok {
		c.out = append(c.out, Chunk{path, s, header + s, n})
		return
	}
	cut := cutPoint(s)
	c.split(path, header, s[:cut], maxTok, maxBytes)
	c.split(path, header, s[cut:], maxTok, maxBytes)
}

// fits reports whether s is within both limits, and its token count when it is. Text
// over the byte limit is never tokenized.
func fits(s string, maxTok, maxBytes int) (int, bool) {
	if len(s) > maxBytes {
		return 0, false
	}
	n := CountTokens(s)
	return n, n <= maxTok
}

// cutPoint returns an index strictly inside s at a rune boundary, after the last
// paragraph break, line break or space in its middle half, else at the middle rune.
func cutPoint(s string) int {
	n := len(s)
	for _, sep := range []string{"\n\n", "\n", " "} {
		if i := strings.LastIndex(s[:3*n/4], sep); i >= n/4 && i+len(sep) < n {
			return i + len(sep)
		}
	}
	cut := n / 2
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut == 0 { // s starts with a rune longer than half of s
		_, cut = utf8.DecodeRuneInString(s)
	}
	return cut
}

// markdownBlocks splits a section at blank lines outside code fences. A fence is one
// block, up to its closing line or the end of the section when it is never closed.
func markdownBlocks(s string) []string {
	var blocks []string
	var code passageFence
	start := 0
	for i := 0; i <= len(s); {
		end := strings.IndexByte(s[i:], '\n')
		if end < 0 {
			end = len(s)
		} else {
			end += i
		}
		if line := s[i:end]; !code.in(line) && strings.TrimSpace(line) == "" {
			if b := strings.TrimSpace(s[start:i]); b != "" {
				blocks = append(blocks, b)
			}
			start = end
		}
		i = end + 1
	}
	if b := strings.TrimSpace(s[start:]); b != "" {
		blocks = append(blocks, b)
	}
	return blocks
}

// pack joins adjacent chunks while the result fits the budget of the first one's
// header. Any two adjacent results exceed the budget together, which bounds the count
// by twice the total tokens over the budget.
func (c *chunker) pack(in []Chunk) []Chunk {
	var out []Chunk
	for _, ch := range in {
		if len(out) > 0 {
			last := &out[len(out)-1]
			header := c.header(last.Section)
			maxTok, maxBytes := c.limits(header)
			content := last.Content + "\n\n" + ch.Content
			// The sum of both counts plus the separator stands in for recounting the join.
			if n := last.tokens + ch.tokens + 1; n <= maxTok && len(content) <= maxBytes {
				*last = Chunk{last.Section, content, header + content, n}
				continue
			}
		}
		out = append(out, ch)
	}
	return out
}
