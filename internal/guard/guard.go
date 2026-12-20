// Package guard implements the cooperative, per-repository Git checkpoint.
package guard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/mateusz-klatt/iris/internal/display"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// rename and hostname are replaced in tests. Neither can be made to fail through
// the file system once the temporary hook exists, and the rollback must be proven.
var (
	rename   = os.Rename
	hostname = os.Hostname
)

func hookPath(ctx context.Context, dir string) (string, error) {
	repo, err := gitinfo.Find(dir)
	if err != nil {
		return "", err
	}
	cmd := proc.OnPath(ctx, "git", "rev-parse", "--path-format=absolute", "--git-path", "hooks")
	cmd.Dir = repo.Worktree
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("find Git hooks directory: %w", err)
	}
	return filepath.Join(strings.TrimSpace(string(out)), "pre-commit"), nil
}

const chainLine = "exec \"$0.iris-original\" \"$@\"\n"

// legacy is the hook earlier versions wrote. It found iris only on PATH, so a commit from a shell
// without it failed with 127 instead of being allowed, as D4 requires.
func legacy(chain bool) []byte {
	s := "#!/bin/sh\n# Iris cooperative guard v1\niris guard check || exit $?\n"
	if chain {
		s += chainLine
	}
	return []byte(s)
}

// wrapper runs the iris recorded at install, then iris from PATH. With neither it says so and
// allows the commit: the guard is cooperative, and a missing binary must not block commits forever.
// A real conflict still refuses. The chained original hook runs either way.
func wrapper(iris string, chain bool) []byte {
	s := "#!/bin/sh\n# Iris cooperative guard v2\n" +
		"iris=" + shellQuote(iris) + "\n" +
		"[ -x \"$iris\" ] || iris=$(command -v iris) || iris=\n" +
		"if [ -n \"$iris\" ]; then\n" +
		"\t\"$iris\" guard check || exit $?\n" +
		"else\n" +
		"\techo \"Iris guard: iris not found; commit not checked\" >&2\n" +
		"fi\n"
	if chain {
		s += chainLine
	}
	return []byte(s)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// ours reports whether b is a hook Iris wrote, of either version and for any recorded path, and
// whether it chains an original. Anything else belongs to the user.
func ours(b []byte) (chain, ok bool) {
	for _, c := range []bool{false, true} {
		if bytes.Equal(b, legacy(c)) {
			return c, true
		}
		lines := strings.SplitAfter(string(b), "\n")
		if len(lines) > 2 && strings.HasPrefix(lines[2], "iris=") {
			lines[2] = "iris=''\n"
			if strings.Join(lines, "") == string(wrapper("", c)) {
				return c, true
			}
		}
	}
	return false, false
}

// Install preserves any existing pre-commit hook and chains it after a successful check. iris is
// the path the hook runs first. A hook Iris wrote before, of either version, is rewritten in
// place and keeps its chained original.
func Install(ctx context.Context, dir, iris string) error {
	p, err := hookPath(ctx, dir)
	if err != nil {
		return err
	}
	old, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	backup := p + ".iris-original"
	chain, mine := ours(old)
	if mine && bytes.Equal(old, wrapper(iris, chain)) {
		return nil
	}
	// An Iris hook is replaced in place and keeps its backup. Anything else becomes the backup.
	keep := old != nil && !mine
	if keep {
		chain = true
		if info, e := os.Lstat(p); e == nil && info.Mode()&os.ModeSymlink != 0 {
			return errors.New("pre-commit is a symlink; choose a regular hook before installing Iris")
		}
		if _, e := os.Lstat(backup); !errors.Is(e, os.ErrNotExist) {
			return errors.New("an Iris hook backup already exists; refusing to replace it")
		}
	}
	if err = os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".iris-hook-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	_, err = f.Write(wrapper(iris, chain))
	err = errors.Join(err, f.Close(), os.Chmod(tmp, 0o700))
	if err == nil && keep {
		err = rename(p, backup)
	}
	if err != nil {
		return err
	}
	if err = rename(tmp, p); err != nil && keep {
		_ = rename(backup, p)
	}
	return err
}

// Remove restores the original hook, refusing to discard later user edits.
func Remove(ctx context.Context, dir string) error {
	p, err := hookPath(ctx, dir)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	chain, ok := ours(b)
	if !ok {
		return errors.New("pre-commit is not an unchanged Iris hook; refusing to remove it")
	}
	if chain {
		if _, err = os.Stat(p + ".iris-original"); err != nil {
			return err
		}
	}
	if err = os.Remove(p); err != nil {
		return err
	}
	if chain {
		return rename(p+".iris-original", p)
	}
	return nil
}

// Report is the guard's answer. Message refuses the commit. Advisories do not:
// the CLI prints them and exits successfully. Folding an advisory into Message
// would make an older guard refuse a commit this policy allows (ADR 037).
type Report struct {
	Message             string
	Advisories          []hubclient.Advisory
	AdvisoryCount       *int
	AdvisoriesTruncated bool
	Conflicts           []hubclient.Claim
	ConflictCount       *int
	ConflictsTruncated  bool
	UncheckedPaths      []string
	UncheckedCount      *int
	UncheckedTruncated  bool
}

// Check inspects both ends of staged renames, including deletions and unusual names.
// Hub errors are returned separately so the CLI can warn and allow a commit.
// The returned message is empty when the only overlaps are advisories.
func Check(ctx context.Context, dir string, hub *hubclient.Client) (string, error) {
	report, err := Classify(ctx, dir, hub)
	if err != nil {
		return "", err
	}
	return report.Message, nil
}

// Classify is Check with the advisory list kept apart from the refusal.
func Classify(ctx context.Context, dir string, hub *hubclient.Client) (Report, error) {
	repo, err := gitinfo.Find(dir)
	if err != nil {
		return Report{}, err
	}
	paths, err := staged(ctx, repo.Worktree)
	if err != nil {
		return Report{}, err
	}
	heads, err := incoming(repo.GitDir)
	if err != nil {
		return Report{}, err
	}
	for _, head := range heads {
		// A staged path equal to an incoming commit's version is that commit's content, not
		// this side's change: only paths that differ from every side are checked.
		differs, err := staged(ctx, repo.Worktree, head)
		if err != nil {
			return Report{}, err
		}
		paths = intersect(paths, differs)
	}
	if len(paths) == 0 {
		return Report{}, nil
	}
	host, err := hub.EffectiveHost(hostname)
	if err != nil {
		return Report{}, err
	}
	branch := repo.Branch
	if len(heads) != 0 {
		// Keep the refusal for local staged changes during a merge or cherry-pick.
		branch = ""
	}
	result, err := checkPaths(ctx, hub, hubclient.CheckRequest{
		CommonDir: repo.CommonDir, Host: host, Worktree: repo.Worktree, WorktreeID: repo.WorktreeID,
		RemoteURL: repo.RemoteURL, RootCommit: repo.RootCommit, Branch: branch, Paths: paths,
	})
	if err != nil {
		return Report{}, err
	}
	return Report{
		Message: result.Message, Conflicts: result.Conflicts,
		Advisories: result.Advisories, AdvisoryCount: result.AdvisoryCount, AdvisoriesTruncated: result.AdvisoriesTruncated,
		ConflictCount: result.ConflictCount, ConflictsTruncated: result.ConflictsTruncated,
		UncheckedPaths: result.UncheckedPaths, UncheckedCount: result.UncheckedCount, UncheckedTruncated: result.UncheckedTruncated,
	}, nil
}

// checkPaths sends staged paths to the hub. A current hub splits usable and unusable
// names in one call when at least one path is usable. On bad_request — an older hub
// refusing the whole list, or any hub when every staged path is unusable — the client
// retries with the usable subset (first current rules, then pre-#712 rules if an older
// hub still refuses globs or colons) and returns the skipped names for display.
func checkPaths(ctx context.Context, hub *hubclient.Client, req hubclient.CheckRequest) (hubclient.CheckResponse, error) {
	result, err := hub.CheckPaths(ctx, req)
	if !hubclient.IsCode(err, "bad_request") {
		return result, err
	}
	prevSkipped := 0
	for _, legacy := range []bool{false, true} {
		usable, skipped := splitGuardPaths(req.Paths, legacy)
		if len(skipped) == prevSkipped {
			continue
		}
		prevSkipped = len(skipped)
		retry := req
		retry.Paths = usable
		result, err = hub.CheckPaths(ctx, retry)
		if err == nil {
			result.UncheckedPaths = skipped
			result.UncheckedCount = nil
			result.UncheckedTruncated = false
			return result, nil
		}
		if !hubclient.IsCode(err, "bad_request") {
			return hubclient.CheckResponse{}, err
		}
	}
	return hubclient.CheckResponse{}, err
}

func splitGuardPaths(paths []string, legacy bool) (usable, skipped []string) {
	usable = make([]string, 0, len(paths))
	for _, p := range paths {
		if guardPathUsable(p, legacy) {
			usable = append(usable, p)
		} else {
			skipped = append(skipped, p)
		}
	}
	return usable, skipped
}

func guardPathUsable(raw string, legacy bool) bool {
	if strings.ContainsAny(raw, "\\\x00") || path.IsAbs(raw) {
		return false
	}
	if legacy && strings.ContainsAny(raw, "*?[]:") {
		return false
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return false
		}
	}
	p := path.Clean(raw)
	if p == "." {
		return false
	}
	if len(p) >= 2 && p[1] == ':' && (('A' <= p[0] && p[0] <= 'Z') || ('a' <= p[0] && p[0] <= 'z')) {
		return false
	}
	return true
}

// UncheckedText warns about staged paths Iris could not compare against claims.
// Every path is escaped onto one line, as AdvisoryText escapes its fields.
func UncheckedText(paths []string, total *int) string {
	count := len(paths)
	if total != nil && *total > count {
		count = *total
	}
	if count == 0 {
		return ""
	}
	noun, pronoun := "paths", "their names"
	if count == 1 {
		noun, pronoun = "path", "its name"
	}
	header := fmt.Sprintf("Iris: guard did not check %d staged %s because Iris cannot compare %s against claims", count, noun, pronoun)
	if len(paths) == 0 {
		return header + "."
	}
	shown := make([]string, len(paths))
	for i, p := range paths {
		shown[i] = display.Inline(p)
	}
	if omitted := count - len(paths); omitted > 0 {
		return fmt.Sprintf("%s: %s (and %d more).", header, strings.Join(shown, ", "), omitted)
	}
	return header + ": " + strings.Join(shown, ", ") + "."
}

// AdvisoryText prints the hub's bounded advisory list after the guard permits the
// commit. It escapes display values and shows missing locations as unknown. total is how many
// the hub found. A hub from before that count says only that it cut the list.
func AdvisoryText(items []hubclient.Advisory, total *int, truncated bool) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	for i, a := range items {
		if i > 0 {
			b.WriteByte(' ')
		}
		worktree, branch := a.Worktree, a.Branch
		if worktree == "" {
			worktree = "unknown"
		}
		if branch == "" {
			branch = "unknown"
		}
		fmt.Fprintf(&b, "Iris: %s is also auto-claimed by %s in worktree %s on branch %s.", display.Inline(a.Path), display.Inline(a.Holder), display.Inline(worktree), display.Inline(branch))
	}
	omitted := 0
	if total != nil {
		omitted = *total - len(items)
	}
	switch {
	case omitted == 1:
		b.WriteString(" 1 more overlap is not listed.")
	case omitted > 1:
		fmt.Fprintf(&b, " %d more overlaps are not listed.", omitted)
	case truncated:
		b.WriteString(" There are more overlaps that are not listed.")
	}
	b.WriteString(" This commit is allowed. These edits can still conflict at rebase or merge.")
	return b.String()
}

// staged lists the paths whose staged content differs from HEAD's, or from the commit given,
// both ends of a rename included. Without a commit it also works before the first commit. A staged
// submodule is listed even when the configuration ignores it, because Git commits it all the same.
func staged(ctx context.Context, worktree string, commit ...string) ([]string, error) {
	args := append(append([]string{"diff", "--cached", "--name-only", "--no-renames", "--ignore-submodules=none", "-z"}, commit...), "--")
	cmd := proc.OnPath(ctx, "git", args...)
	cmd.Dir = worktree
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	paths := []string{}
	for _, p := range bytes.Split(out, []byte{0}) {
		if len(p) > 0 {
			paths = append(paths, string(p))
		}
	}
	return paths, nil
}

// incoming lists the commits a merge or a cherry-pick in progress brings in: every MERGE_HEAD of
// an octopus merge, or the CHERRY_PICK_HEAD, read from this worktree's own git directory. A
// revert is not among them: reverting a commit is this side's change to its files.
func incoming(gitDir string) ([]string, error) {
	var heads []string
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD"} {
		data, err := os.ReadFile(filepath.Join(gitDir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		heads = append(heads, strings.Fields(string(data))...)
	}
	return heads, nil
}

func intersect(a, b []string) []string {
	in := map[string]bool{}
	for _, p := range b {
		in[p] = true
	}
	out := []string{}
	for _, p := range a {
		if in[p] {
			out = append(out, p)
		}
	}
	return out
}
