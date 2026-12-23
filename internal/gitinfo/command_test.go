package gitinfo

import (
	"errors"
	"testing"
)

// Git for Windows fails in a directory whose path has a name ending in a dot or a space, or it
// answers for the directory without that ending. Elsewhere such names are ordinary ones.
func TestGitIsNotStartedWhereItCouldAnswerForAnotherCheckout(t *testing.T) {
	for root, refused := range map[string]bool{
		`C:\outer\child `:              true,
		`C:\outer\child.`:              true,
		`\\?\C:\outer\child `:          true,
		`\\?\C:\outer\mid.\repo`:       true,
		`C:\outer\mid \repo`:           true,
		`C:/outer/mid /repo`:           true,
		`\\server\share\child `:        true,
		`\\?\UNC\server\share\child. `: true,
		`\\.\C:\outer\child `:          true,
		`\\?\unc\server.\share\child.`: true,
		`C:\`:                          false,
		`C:\outer\.hidden\a b\c.d`:     false,
		`\\?\C:\outer\child`:           false,
		`\\server\share\child`:         false,
		`/outer/child `:                false,
		`/\outer/child.`:               false,
		`relative/child `:              false,
		// Only the volume has a dot at the end here, and it is no directory.
		`\\.\C:\outer\child`:                      false,
		`\\server.example.com.\share\child`:       false,
		`\\?\UNC\server.example.com.\share\child`: false,
		`\\server.`: false,
	} {
		if err := Command(t.Context(), root, "status").Err; errors.Is(err, ErrGitRoot) != refused {
			t.Errorf("git in %q: %v, refused should be %v", root, err, refused)
		}
	}

	const root = `C:\outer\child `
	attempt := &Attempt{}
	if status, err := StatusScope(t.Context(), root, FullScope, attempt); !errors.Is(err, ErrGitRoot) || status != nil || attempt.Started() {
		t.Errorf("status = %v, %v, started %v", status, err, attempt.Started())
	}
	if links, err := Gitlinks(t.Context(), root); !errors.Is(err, ErrGitRoot) || links != nil {
		t.Errorf("gitlinks = %v, %v", links, err)
	}
	if _, _, err := LineEndings(t.Context(), root); !errors.Is(err, ErrGitRoot) {
		t.Errorf("line endings: %v", err)
	}
}
