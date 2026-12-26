package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/LeonardoIz/cellar/internal/embeddings"
)

// squeeze drops whitespace, which is all chunking may drop.
func squeeze(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

// checkChunks asserts the invariants every chunking result must hold and that the
// contents, in order, keep every non-space character of body and fields.
func checkChunks(t *testing.T, cs []Chunk, title, body string, fields map[string]string) {
	t.Helper()
	if len(cs) == 0 || len(cs) > MaxObjectPassages {
		t.Fatalf("%d chunks", len(cs))
	}
	var all strings.Builder
	for i, c := range cs {
		if strings.TrimSpace(c.Text) == "" || len(c.Text) > embeddings.MaxTextBytes || !utf8.ValidString(c.Text) || !utf8.ValidString(c.Content) {
			t.Fatalf("chunk %d invalid: %d bytes", i, len(c.Text))
		}
		if !strings.HasPrefix(c.Text, "Title: "+title+"\n") || !strings.HasSuffix(c.Text, c.Content) {
			t.Fatalf("chunk %d text does not wrap its content: %q", i, c.Text[:min(len(c.Text), 80)])
		}
		if n := CountTokens(c.Text); n > maxPassageTokens+64 {
			t.Fatalf("chunk %d has %d tokens", i, n)
		}
		all.WriteString(c.Content)
	}
	want := squeeze(body)
	for _, k := range []string{"next_action", "progress"} { // sorted keys used in tests
		want += squeeze(fields[k])
	}
	if got := squeeze(all.String()); got != want {
		t.Fatalf("content lost or reordered: %d runes, want %d", utf8.RuneCountInString(got), utf8.RuneCountInString(want))
	}
}

func texts(cs []Chunk) map[string]bool {
	m := map[string]bool{}
	for _, c := range cs {
		m[c.Text] = true
	}
	return m
}

func para(seed string, words int) string {
	var b strings.Builder
	for i := range words {
		fmt.Fprintf(&b, "%s%d ", seed, i)
	}
	return strings.TrimSpace(b.String())
}

func TestObjectChunksRejectsInvalidInput(t *testing.T) {
	if _, err := ObjectChunks(TypeDocument, strings.Repeat("x", embeddings.MaxTextBytes), "x", nil); err == nil {
		t.Fatal("accepted oversized header")
	}
	if _, err := ObjectChunks(TypeNote, "Private", "body", nil); err != ErrNotFound {
		t.Fatalf("private note: %v", err)
	}
}

// The passages of markdown-v1 split at the fences it has always seen. If this changes, so must ChunkingVersion.
func TestPassageFencesAreFixed(t *testing.T) {
	cs := must(ObjectChunks(TypeDocument, "Doc", "````\n```\n# A\na\n````\n# B\n```x```\n# C", nil))
	var got []string
	for _, c := range cs {
		got = append(got, c.Section+"|"+c.Content)
	}
	if want := []string{"|````\n```", "A|# A\na\n````\n# B\n```x```", "C|# C"}; !slices.Equal(got, want) {
		t.Fatalf("passages %q", got)
	}
	if got := markdownBlocks("```\na\n\nb\n```go\n\nc\n\n```d```\n\ne"); !slices.Equal(got, []string{"```\na\n\nb\n```go", "c", "```d```\n\ne"}) {
		t.Fatalf("blocks %q", got)
	}
}

func TestObjectChunksSections(t *testing.T) {
	body := "Intro line.\r\n\r\n# Alpha\n\nAlpha text.\n\n## Beta ##\nBeta text.\n```\n# not a heading\n```\n### Gamma\nGamma text.\n# Delta\nDelta text."
	fields := map[string]string{"progress": "Half done.", "next_action": "Ship it."}
	cs := must(ObjectChunks(TypeHandoff, "Plan", body, fields))
	checkChunks(t, cs, "Plan", body, fields)
	want := []struct{ section, content string }{
		{"", "Intro line."},
		{"Alpha", "# Alpha\n\nAlpha text."},
		{"Alpha > Beta", "## Beta ##\nBeta text.\n```\n# not a heading\n```"},
		{"Alpha > Beta > Gamma", "### Gamma\nGamma text."},
		{"Delta", "# Delta\nDelta text."},
		{"next_action", "Ship it."},
		{"progress", "Half done."},
	}
	if len(cs) != len(want) {
		t.Fatalf("%d chunks: %+v", len(cs), cs)
	}
	for i, w := range want {
		if cs[i].Section != w.section || cs[i].Content != w.content {
			t.Fatalf("chunk %d = %q %q, want %q %q", i, cs[i].Section, cs[i].Content, w.section, w.content)
		}
	}
	if cs[2].Text != "Title: Plan\nType: handoff\nSection: Alpha > Beta\n\n"+want[2].content {
		t.Fatalf("text %q", cs[2].Text)
	}
	again := must(ObjectChunks(TypeHandoff, "Plan", body, fields))
	for i := range cs {
		if cs[i] != again[i] {
			t.Fatal("chunking is not deterministic")
		}
	}

	// A blank object still yields one passage carrying its title.
	cs = must(ObjectChunks(TypeDocument, "Only title", " \n\t", nil))
	if len(cs) != 1 || cs[0].Content != "" || cs[0].Text != "Title: Only title\nType: document\n\n" {
		t.Fatalf("blank %+v", cs)
	}
	if _, err := ObjectChunks(TypeDocument, "Bad", "a\xffb", nil); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
}

func TestObjectChunksReuseAcrossEdits(t *testing.T) {
	// "Long" exceeds one passage, so each paragraph is a passage of its own.
	long := []string{para("one", 150), para("two", 150), para("three", 150), para("four", 150)}
	build := func(paras []string, extra string) string {
		return extra + "# Short\nShort text.\n\n# Long\n" + strings.Join(paras, "\n\n") + "\n\n# Tail\nTail text."
	}
	base := must(ObjectChunks(TypeDocument, "Doc", build(long, ""), nil))
	checkChunks(t, base, "Doc", build(long, ""), nil)
	if len(base) != 6 {
		t.Fatalf("%d chunks, want short, four paragraphs and tail", len(base))
	}

	edited := append([]string(nil), long...)
	edited[2] = strings.Replace(edited[2], "three7 ", "changed ", 1)
	cs := must(ObjectChunks(TypeDocument, "Doc", build(edited, ""), nil))
	old := texts(base)
	changed := 0
	for _, c := range cs {
		if !old[c.Text] {
			changed++
		}
	}
	if len(cs) != len(base) || changed != 1 {
		t.Fatalf("editing one paragraph changed %d of %d passages", changed, len(cs))
	}

	// Inserting a section before everything shifts ordinals but keeps every text.
	cs = must(ObjectChunks(TypeDocument, "Doc", build(long, "# New\nNew text.\n\n"), nil))
	now := texts(cs)
	for txt := range old {
		if !now[txt] {
			t.Fatalf("passage lost after insertion: %q", txt[:60])
		}
	}
}

func TestObjectChunksPathological(t *testing.T) {
	big := 256 << 10
	cases := map[string]string{
		"one long word":    strings.Repeat("a", big),
		"emoji run":        strings.Repeat("😀", big/4),
		"combining marks":  strings.Repeat("e\u0301", big/3),
		"mixed scripts":    strings.Repeat("日本語のテキスト Ελληνικά עברית 😀👩‍👩‍👧 ", big/80),
		"tiny sections":    strings.Repeat("# h\nx\n", big/6),
		"blank lines":      strings.Repeat("\n", big/2) + "end",
		"long heading":     "# " + strings.Repeat("ab ", big/4) + "\nbody",
		"unclosed fence":   "```\n" + strings.Repeat("code line here\n", big/16),
		"deep headings":    strings.Repeat("###### "+strings.Repeat("ü", 200)+"\ntext\n", 300),
		"crlf paragraphs":  strings.Repeat(para("w", 40)+"\r\n\r\n", 200),
		"many tiny blocks": "# One\n" + strings.Repeat("x\n\n", big/3),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if len(body) > maxObjectBody {
				body = body[:maxObjectBody]
				for !utf8.ValidString(body) {
					body = body[:len(body)-1]
				}
			}
			start := time.Now()
			cs, err := ObjectChunks(TypeDocument, strings.Repeat("ü", 200), body, nil)
			if err != nil {
				t.Fatal(err)
			}
			checkChunks(t, cs, strings.Repeat("ü", 200), body, nil)
			if d := time.Since(start); d > 20*time.Second {
				t.Fatalf("took %v", d)
			}
		})
	}
}

func TestObjectChunksTokenTarget(t *testing.T) {
	body := "# Section\n" + strings.Repeat(para("word", 60)+"\n\n", 40) + strings.Repeat("長", 3000)
	cs := must(ObjectChunks(TypeDocument, "Doc", body, nil))
	checkChunks(t, cs, "Doc", body, nil)
	for i, c := range cs {
		// Packing is not needed here, so every passage stays near the default target.
		if n := CountTokens(c.Text); n > passageTokens+4 {
			t.Fatalf("chunk %d has %d tokens", i, n)
		}
	}
}
