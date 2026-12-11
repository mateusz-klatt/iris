package store

import (
	"errors"
	"math"
	"sort"
	"strings"
	"unicode/utf8"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// literalMatch requires every whitespace-separated term, with punctuation and
// quotes treated as text rather than FTS5 query operators. SQLite still tokenizes
// that text: this is full-text search, not an exact substring match.
func literalMatch(query string) string {
	terms := strings.Fields(query)
	for i, term := range terms {
		terms[i] = `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
	}
	return strings.Join(terms, " ")
}

// FTS5 reports invalid MATCH input as SQLITE_ERROR, even when it occurs while
// stepping rows. Keep driver and I/O failures distinct from invalid searches.
func matchError(err error) error {
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_ERROR {
		return fail("bad_request", "invalid message search")
	}
	return err
}

// The full-text index MessageSearch is shared by all mail. Looking a term up in it costs
// more when the term occurs, wherever it occurs, so a caller who may not see every
// message could time a search to learn whether hidden mail holds a word (issue #665).
// Such a caller's search therefore never touches the index: it reads the messages the
// caller may see and tests each one here. textSearch gives the answer MATCH would give
// for literalMatch(query), and its snippet is the one FTS5's snippet() gives with empty
// highlight marks, an ellipsis and 16 tokens. unicode61Runs reproduces SQLite's own
// unicode61 tokenizer.
type textSearch struct {
	phrases [][]string
}

// newTextSearch reads a query as literalMatch does: each whitespace-separated term is
// one phrase. A phrase without tokens, such as "*", constrains nothing, as in FTS5, but
// a search of nothing else finds nothing.
func newTextSearch(query string) (textSearch, error) {
	// FTS5 refuses an empty query, and one with NUL, where it stops reading before the
	// closing quote.
	if literalMatch(query) == "" || strings.ContainsRune(query, 0) {
		return textSearch{}, fail("bad_request", "invalid message search")
	}
	var s textSearch
	for _, term := range strings.Fields(query) {
		var phrase []string
		for _, token := range tokenize(term) {
			phrase = append(phrase, token.text)
		}
		if len(phrase) > 0 {
			s.phrases = append(s.phrases, phrase)
		}
	}
	return s, nil
}

// searchToken is one token as unicode61 folds it, with its byte range in the text.
type searchToken struct {
	text       string
	start, end int
}

// tokenize splits text as SQLite's unicode61 tokenizer does with its default options:
// runs of token characters, each folded alone, separated by everything else. A mark
// that unicode61 drops, such as a combining accent, continues a token but cannot start
// one.
func tokenize(text string) []searchToken {
	var tokens []searchToken
	var folded []byte
	start := -1
	for i := 0; i < len(text); {
		r, size := rune(text[i]), 1
		if r >= utf8.RuneSelf {
			r, size = utf8.DecodeRuneInString(text[i:])
		}
		fold, token := unicode61Fold(r)
		switch {
		case token && fold >= 0:
			if start < 0 {
				start, folded = i, folded[:0]
			}
			folded = utf8.AppendRune(folded, fold)
		case token && start >= 0: // dropped inside a token
		case start >= 0:
			tokens = append(tokens, searchToken{string(folded), start, i})
			start = -1
		}
		i += size
	}
	if start >= 0 {
		tokens = append(tokens, searchToken{string(folded), start, len(text)})
	}
	return tokens
}

// unicode61Run starts a run of characters that unicode61 treats alike: as separators,
// dropped from their token, or each folded to itself plus fold.
type unicode61Run struct {
	first rune
	fold  int32
}

const (
	unicode61Separator int32 = math.MinInt32
	unicode61Dropped   int32 = math.MinInt32 + 1
)

// unicode61Fold says whether r is a token character and what it folds to; a fold
// below zero drops the character from the token it continues.
func unicode61Fold(r rune) (rune, bool) {
	if r < utf8.RuneSelf {
		switch {
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A', true
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r, true
		}
		return 0, false
	}
	run := unicode61Runs[sort.Search(len(unicode61Runs), func(i int) bool { return unicode61Runs[i].first > r })-1]
	switch run.fold {
	case unicode61Separator:
		return 0, false
	case unicode61Dropped:
		return -1, true
	}
	return r + run.fold, true
}

// instances lists where each phrase occurs in each column, in token positions.
type searchInstance struct {
	phrase, column, at int
}

func (s textSearch) instances(columns [][]searchToken) []searchInstance {
	var found []searchInstance
	for c, tokens := range columns {
		for at := range tokens {
			for p, phrase := range s.phrases {
				if at+len(phrase) <= len(tokens) && phraseAt(tokens[at:], phrase) {
					found = append(found, searchInstance{p, c, at})
				}
			}
		}
	}
	return found
}

func phraseAt(tokens []searchToken, phrase []string) bool {
	for i, token := range phrase {
		if tokens[i].text != token {
			return false
		}
	}
	return true
}

// matches reports whether every phrase occurs in one of the columns.
func (s textSearch) matches(columns ...string) bool {
	if len(s.phrases) == 0 {
		return false
	}
	// In ASCII text every token is a run of letters and digits in lower case, so a token
	// that is not part of the text in lower case is not one of its tokens.
	if ascii := strings.ToLower(strings.Join(columns, "\x00")); isASCII(ascii) {
		for _, phrase := range s.phrases {
			for _, token := range phrase {
				if !strings.Contains(ascii, token) {
					return false
				}
			}
		}
	}
	tokens := make([][]searchToken, len(columns))
	for i, column := range columns {
		tokens[i] = tokenize(column)
	}
	return s.matchesTokens(tokens)
}

func isASCII(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func (s textSearch) matchesTokens(columns [][]searchToken) bool {
	seen := make([]bool, len(s.phrases))
	for _, found := range s.instances(columns) {
		seen[found.phrase] = true
	}
	for _, ok := range seen {
		if !ok {
			return false
		}
	}
	return true
}

const snippetTokens = 16

// snippet chooses the column and the window of snippetTokens tokens that FTS5's snippet
// chooses: the most distinct phrases, then the most occurrences, centred on them, or a
// window from a sentence's start when that scores better. It returns that window's text
// with an ellipsis where text is left out.
func (s textSearch) snippet(columns ...string) string {
	tokens := make([][]searchToken, len(columns))
	for i, column := range columns {
		tokens[i] = tokenize(column)
	}
	found := s.instances(tokens)
	score := func(column, from int) (int, int, int) {
		seen := make([]bool, len(s.phrases))
		total, first, last := 0, -1, 0
		for _, in := range found {
			if in.column == column && in.at >= from && in.at < from+snippetTokens {
				total += 1000
				if seen[in.phrase] {
					total -= 999
				}
				seen[in.phrase] = true
				if first < 0 {
					first = in.at
				}
				last = in.at + len(s.phrases[in.phrase])
			}
		}
		return total, first, last
	}
	bestScore, bestColumn, bestStart := 0, 0, 0
	for column, columnTokens := range tokens {
		size := len(columnTokens)
		starts := sentenceStarts(columns[column], columnTokens)
		for _, in := range found {
			if in.column != column {
				continue
			}
			total, first, last := score(column, in.at)
			if total > bestScore {
				start := first - (snippetTokens-(last-first))/2
				start = max(min(start, size-snippetTokens), 0)
				bestScore, bestColumn, bestStart = total, column, start
			}
			if size > snippetTokens {
				j := 0
				for j < len(starts)-1 && starts[j+1] <= in.at {
					j++
				}
				if starts[j] < in.at {
					total, _, _ = score(column, starts[j])
					total += 100
					if starts[j] == 0 {
						total += 20
					}
					if total > bestScore {
						bestScore, bestColumn, bestStart = total, column, starts[j]
					}
				}
			}
		}
	}
	text, columnTokens := columns[bestColumn], tokens[bestColumn]
	end := bestStart + snippetTokens - 1
	var out strings.Builder
	from := 0
	if bestStart > 0 {
		out.WriteString("…")
		from = columnTokens[bestStart].start
	}
	if end >= len(columnTokens)-1 {
		out.WriteString(text[from:])
	} else {
		out.WriteString(text[from:columnTokens[end].end])
		out.WriteString("…")
	}
	return out.String()
}

// sentenceStarts lists the tokens FTS5's snippet treats as starting a sentence: the first,
// and any after a full stop or colon and white space.
func sentenceStarts(text string, tokens []searchToken) []int {
	starts := []int{}
	for i, token := range tokens {
		if i == 0 {
			starts = append(starts, 0)
			continue
		}
		before := strings.TrimRight(text[:token.start], " \t\n\r")
		if len(before) < token.start && (strings.HasSuffix(before, ".") || strings.HasSuffix(before, ":")) {
			starts = append(starts, i)
		}
	}
	return starts
}
