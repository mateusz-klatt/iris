package gitinfo

import (
	"bytes"
	"compress/zlib"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ErrNotRepo means start is not inside a git worktree: no .git lies above it, or the nearest one is
// that of Codex's memories.
var ErrNotRepo = errors.New("not a git worktree")

// ErrUnreadable means a .git lies above start but cannot be stat'ed, read or parsed. Such a
// directory is in a checkout Iris cannot place, not outside git (ADR 034).
var ErrUnreadable = errors.New("a .git above this directory cannot be read")

// FolderRemote stands before the folder on this computer that a checkout was cloned from, as in
// folder::/src/shop and folder::D:/src/shop. The hub looks only such a folder up among the ones it knows,
// because it can't tell by itself: D:/src/shop is a folder on Windows, and the SSH host D on Linux. To
// git the form would be a remote helper called folder, so no remote's address has it.
const FolderRemote = "folder::"

// Repo is the identity a hook can learn without executing git.
type Repo struct {
	Worktree   string // absolute worktree root
	GitDir     string // this worktree's git directory
	CommonDir  string // shared git directory
	RemoteURL  string // origin, or the first remote, with credentials removed; see FolderRemote
	RootCommit string // empty when the root is not cheap to read
	Branch     string // empty when HEAD is detached
	HeadOID    string // HEAD commit OID when resolved without git; empty on unborn or reftable
	// WorktreeID names the worktree root by device and inode, the same through every path to
	// it; empty where it cannot be measured.
	WorktreeID string
}

// Find walks up from start and reads .git. A linked worktree whose .git is a
// file is followed. RootCommit is set only when a short loose-object walk
// reaches a parentless commit.
func Find(start string) (Repo, error) {
	dir := start
	var err error
	// On Windows filepath.Abs calls GetFullPathName, which can normalize the
	// trailing space or dot that a verbatim path was chosen to preserve.
	if !filepath.IsAbs(start) || !strings.HasPrefix(start, `\\?\`) {
		dir, err = filepath.Abs(start)
	}
	if start == "" || err != nil {
		return Repo{}, ErrNotRepo
	}
	for {
		gitPath := filepath.Join(dir, ".git")
		info, statErr := os.Stat(gitPath)
		// A .git that is there but cannot be followed, as a dangling link or one this user may
		// not stat, is not the absence of one: reading it as a file fails as unreadable.
		present := statErr == nil || !errors.Is(statErr, fs.ErrNotExist)
		if !present {
			_, err := os.Lstat(gitPath)
			present = err == nil
		}
		if present {
			if codexMemories(dir) {
				return Repo{}, ErrNotRepo
			}
			dir = verbatimRoot(dir)
			gitPath = filepath.Join(dir, ".git")
			gitDir := gitPath
			if statErr != nil || !info.IsDir() {
				var err error
				gitDir, err = readGitdirFile(gitPath)
				if err != nil {
					return Repo{}, err
				}
			}
			return readRepo(dir, gitDir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return Repo{}, ErrNotRepo
		}
		dir = parent
	}
}

// codexMemories is whether dir is the folder where Codex keeps its memories. Codex makes a git
// repository there itself, and makes it anew every few days. Taken for a project, each of those
// histories would become another one (#986).
func codexMemories(dir string) bool {
	const folder = "memories"
	// Codex's own folder can be on a disk that doesn't answer, so no other checkout asks for it.
	// Some file systems ignore case.
	if !strings.EqualFold(filepath.Base(dir), folder) {
		return false
	}
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		user, _ := os.UserHomeDir()
		home = filepath.Join(user, ".codex")
	}
	// The folder can have other paths. Without it, codex is nil, and SameFile finds nothing equal.
	here, _ := os.Stat(dir)
	codex, _ := os.Stat(filepath.Join(home, folder))
	return os.SameFile(here, codex)
}

func readRepo(worktree, gitDir string) (Repo, error) {
	gitDir = filepath.Clean(gitDir)
	common := gitDir
	if b, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		p := strings.TrimSpace(string(b))
		if p != "" {
			if !filepath.IsAbs(p) {
				p = filepath.Join(gitDir, p)
			}
			common = filepath.Clean(p)
		}
	}
	branch, sha := readHEAD(gitDir, common)
	return Repo{
		Worktree:   worktree,
		GitDir:     gitDir,
		CommonDir:  common,
		RemoteURL:  readRemote(common),
		RootCommit: rootCommit(common, sha),
		Branch:     branch,
		HeadOID:    sha,
		WorktreeID: directoryID(worktree),
	}, nil
}

func readGitdirFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", ErrUnreadable
	}
	line := strings.TrimSpace(string(b))
	const prefix = "gitdir:"
	if !strings.HasPrefix(line, prefix) {
		return "", ErrUnreadable
	}
	gitDir := strings.TrimSpace(line[len(prefix):])
	if gitDir == "" {
		return "", ErrUnreadable
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(filepath.Dir(path), gitDir)
	}
	return filepath.Clean(gitDir), nil
}

func readHEAD(gitDir, common string) (branch, sha string) {
	b, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return "", ""
	}
	text := strings.TrimSpace(string(b))
	const refPrefix = "ref:"
	if strings.HasPrefix(text, refPrefix) {
		ref := strings.TrimSpace(text[len(refPrefix):])
		// A reftable repository keeps HEAD in its table and leaves this fixed placeholder in the
		// file, whatever branch is checked out.
		if ref == "refs/heads/.invalid" {
			return "", ""
		}
		branch = strings.TrimPrefix(ref, "refs/heads/")
		return branch, resolveRef(gitDir, common, ref)
	}
	if isSHA(text) {
		return "", text
	}
	return "", ""
}

func resolveRef(gitDir, common, ref string) string {
	for _, dir := range []string{gitDir, common} {
		if b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(ref))); err == nil {
			sha := strings.TrimSpace(string(b))
			if isSHA(sha) {
				return sha
			}
		}
		if sha := packedRef(filepath.Join(dir, "packed-refs"), ref); sha != "" {
			return sha
		}
	}
	return ""
}

func packedRef(path, ref string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
			continue
		}
		sha, name, ok := strings.Cut(line, " ")
		if !ok || name != ref || !isSHA(sha) {
			continue
		}
		return sha
	}
	return ""
}

func readRemote(common string) string {
	b, err := os.ReadFile(filepath.Join(common, "config"))
	if err != nil {
		return ""
	}
	var section string
	var origin, first, folder string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(line)
			continue
		}
		key, raw, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "url" {
			continue
		}
		val := unquote(strings.TrimSpace(raw))
		if val == "" || !strings.Contains(section, "[remote ") {
			continue
		}
		if first == "" {
			first = val
		}
		if strings.Contains(section, `"origin"`) {
			// Only origin says where a clone came from. Under another name a folder can be a second project,
			// from which this one took something over, and the two would become one (#986). So can the folder
			// of an origin with two addresses.
			folder = ""
			if origin == "" {
				folder = sourceFolder(configString(raw))
			}
			origin = val
		}
	}
	if folder != "" {
		return FolderRemote + folder
	}
	if origin != "" {
		return StripRemoteCredentials(origin)
	}
	return StripRemoteCredentials(first)
}

// sourceFolder is remote, with slashes, if it is the path of a folder on this computer, and otherwise "".
func sourceFolder(remote string) string {
	// Two slashes and a login are a misspelled address, also where the system would take them for a path.
	if !filepath.IsAbs(remote) || StripRemoteCredentials(remote) != remote {
		return ""
	}
	folder := filepath.Clean(remote)
	if strings.Contains(remote, "..") {
		// git clone ../shop leaves /src/app/../shop. Clean only crosses names out, and that is another folder
		// if app is a link. So the disk has to agree.
		named, _ := os.Stat(remote)
		cleaned, _ := os.Stat(folder)
		if !os.SameFile(named, cleaned) {
			return ""
		}
	}
	return filepath.ToSlash(folder)
}

func unquote(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

const maxRootWalk = 128

// rootCommit follows first parents through loose objects only.
// A pack, a missing object, or a long history means the root is not cheap.
func rootCommit(common, sha string) string {
	if !isSHA(sha) {
		return ""
	}
	cur := sha
	for range maxRootWalk {
		parents, ok := looseParents(common, cur)
		if !ok {
			return ""
		}
		if len(parents) == 0 {
			return cur
		}
		cur = parents[0]
	}
	return ""
}

func looseParents(common, sha string) ([]string, bool) {
	if len(sha) < 3 {
		return nil, false
	}
	f, err := os.Open(filepath.Join(common, "objects", sha[:2], sha[2:]))
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	r, err := zlib.NewReader(f)
	if err != nil {
		return nil, false
	}
	defer func() { _ = r.Close() }()
	body, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return nil, false
	}
	header, rest, ok := bytes.Cut(body, []byte{0})
	if !ok || !bytes.HasPrefix(header, []byte("commit ")) {
		return nil, false
	}
	var parents []string
	for _, line := range bytes.Split(rest, []byte("\n")) {
		if len(line) == 0 {
			break
		}
		if bytes.HasPrefix(line, []byte("parent ")) {
			parents = append(parents, string(line[len("parent "):]))
		}
	}
	return parents, true
}

func isSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}
