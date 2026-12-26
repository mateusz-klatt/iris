package gitinfo

import (
	"bytes"
	"context"
	"errors"
)

// ErrDiffIndexTooLarge is returned when git diff-index stdout exceeds diffIndexLimit.
var ErrDiffIndexTooLarge = errors.New("git diff-index exceeds reconciliation limit")

// diffIndexLimit bounds git diff-index --cached stdout, matching statusLimit so a massive
// diff cannot allocate without limit inside a shell reconcile hook (ADR 054).
const diffIndexLimit = statusLimit

// limitedDiff caps stdout writes at diffIndexLimit without embedding bytes.Buffer (which
// would expose ReadFrom to io.Copy and bypass Write).
type limitedDiff struct {
	kept   bytes.Buffer
	capped bool
}

func (b *limitedDiff) Write(p []byte) (int, error) {
	if b.kept.Len()+len(p) > diffIndexLimit {
		b.capped = true
		return 0, ErrDiffIndexTooLarge
	}
	return b.kept.Write(p)
}

// DiffIndexCached compares treeish against the index without touching the working tree or
// taking .git/index.lock, returning the literal paths whose index entry differs from treeish
// (ADR 054).
func DiffIndexCached(ctx context.Context, root, treeish string) ([]string, error) {
	cmd := gitCommand(ctx, root, "--no-optional-locks", "diff-index", "--cached", "--raw", "--no-renames", "-z", treeish)
	var out limitedDiff
	cmd.Stdout = &out
	finish, err := start(ctx, cmd)
	if err != nil {
		return nil, err
	}
	err = cmd.Wait()
	finish()
	if err != nil {
		if out.capped {
			return nil, ErrDiffIndexTooLarge
		}
		return nil, err
	}
	return ParseDiffIndex(out.kept.Bytes())
}

// ParseDiffIndex parses NUL-delimited `git diff-index --raw --no-renames -z` output into
// literal paths. Each record is a colon-prefixed header followed by its NUL-terminated path.
func ParseDiffIndex(raw []byte) ([]string, error) {
	entries := bytes.Split(raw, []byte{0})
	paths := []string{}
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) == 0 {
			continue
		}
		if e[0] != ':' || i+1 >= len(entries) || len(entries[i+1]) == 0 {
			return nil, errors.New("invalid git diff-index record")
		}
		paths = append(paths, string(entries[i+1]))
		i++
	}
	return paths, nil
}
