package store

import (
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

func repositoryName(remote, worktree string) string {
	if name, _ := repositoryRemoteName(remote); name != "" {
		return name
	}
	return worktreeName(worktree)
}

func worktreeName(worktree string) string {
	return path.Base(strings.ReplaceAll(worktree, "\\", "/"))
}

// repositoryRemoteName also reports whether the name came from a path.
// A host with no path can name a new repository, but its userinfo never can.
func repositoryRemoteName(remote string) (string, bool) {
	remote = strings.TrimSpace(gitinfo.StripRemoteCredentials(remote))
	if u, err := url.Parse(remote); err == nil {
		if u.Host != "" && u.Path == "" {
			return strings.TrimSuffix(u.Host, ".git"), false
		}
		if u.Path != "" {
			remote = u.Path
		}
	}
	// Also covers scp-style remotes, whose colon separates the host and path.
	if _, tail, ok := strings.Cut(remote, ":"); ok {
		remote = tail
	}
	remote = strings.TrimSuffix(strings.TrimRight(remote, "/"), ".git")
	if remote != "" && path.Base(remote) != "." {
		return path.Base(remote), true
	}
	return "", false
}

type repositoryRename struct {
	from, to string
}

// Name evidence uses the existing alias table. Repository resolution never
// asks for this kind of alias.
const namePathAliasKind = "name-path"

// The old name derivation could store a bare username or password from a
// pathless URL. A name with @ is safe to keep when the repository's own paths
// explain it. Other such names lose the part before the last @.
func (t *transaction) cleanStoredRepositoryNames() (map[string]repositoryRename, error) {
	rows, err := t.rows(`SELECT id,root_commit,name FROM Repository WHERE instr(name,'@')>0 AND NOT EXISTS
		(SELECT 1 FROM RepositoryAlias WHERE repository_id=Repository.id AND alias GLOB 'outside:*')`)
	if err != nil {
		return nil, err
	}
	type candidate struct{ id, root, name string }
	var candidates []candidate
	for rows.Next() {
		var c candidate
		rows.Scan(&c.id, &c.root, &c.name)
		candidates = append(candidates, c)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	renamed := make(map[string]repositoryRename)
	for _, c := range candidates {
		supported, err := t.repositoryNameSupported(c.id, c.root, c.name)
		if err != nil {
			return nil, err
		}
		if supported {
			continue
		}
		name := c.name[strings.LastIndexByte(c.name, '@')+1:]
		if _, err := t.exec("UPDATE Repository SET name=? WHERE id=?", name, c.id); err != nil {
			return nil, err
		}
		renamed[c.id] = repositoryRename{from: c.name, to: name}
	}
	return renamed, nil
}

// WorktreeAlias has no repository id. Its host, normalised path and root
// must agree with an execution or a local alias of this repository.
const repositoryNameEvidenceSQL = `SELECT 'alias',alias FROM RepositoryAlias WHERE repository_id=?1
	UNION ALL SELECT 'worktree',worktree FROM Execution WHERE repository_id=?1
	UNION ALL SELECT 'remote',w.remote_url FROM WorktreeAlias w WHERE w.root_commit=?2 AND (
		EXISTS (SELECT 1 FROM RepositoryAlias a WHERE a.repository_id=?1
			AND a.alias='local:'||w.host_id||':'||replace(w.worktree,'\','/'))
		OR EXISTS (SELECT 1 FROM Execution e WHERE e.repository_id=?1 AND e.host_id=w.host_id
			AND replace(e.worktree,'\','/')=replace(w.worktree,'\','/')))`

func (t *transaction) repositoryNameSupported(repo, root, name string) (bool, error) {
	rows, err := t.rows(repositoryNameEvidenceSQL, repo, root)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, value string
		rows.Scan(&kind, &value)
		switch kind {
		case "alias":
			if aliasSupportsRepositoryName(value, name) {
				return true, nil
			}
		case "worktree":
			if worktreeName(value) == name {
				return true, nil
			}
		case "remote":
			if base, fromPath := repositoryRemoteName(value); fromPath && base == name {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

func aliasSupportsRepositoryName(alias, name string) bool {
	kind, value, _ := strings.Cut(alias, ":")
	switch kind {
	case namePathAliasKind:
		return value == name
	case "local":
		_, worktree, _ := strings.Cut(value, ":")
		return worktreeName(worktree) == name
	case "gitdir":
		_, dir, _ := strings.Cut(value, ":")
		return gitDirectorySupportsName(dir, name)
	case "remote":
		return remoteAliasSupportsName(value, name)
	case "checkout":
		// The captures are the quoted worktree and shared Git directory.
		fields := checkoutPrefix.FindStringSubmatch(alias)
		if fields != nil {
			worktree, _ := strconv.Unquote(fields[1])
			dir, _ := strconv.Unquote(fields[2])
			if worktreeName(worktree) == name || gitDirectorySupportsName(dir, name) {
				return true
			}
			remote, _ := strconv.Unquote(alias[len(fields[0]):])
			if literal, ok := strings.CutPrefix(remote, "literal:"); ok {
				base, fromPath := repositoryRemoteName(literal)
				return fromPath && base == name
			}
			if normalized, ok := strings.CutPrefix(remote, "remote:"); ok {
				return remoteAliasSupportsName(normalized, name)
			}
		}
	}
	return false
}

func remoteAliasSupportsName(alias, name string) bool {
	_, remotePath, _ := strings.Cut(alias, "/")
	// The alias already dropped the .git suffix. The name derivation can
	// also cut at a colon, even when it came from a URL path.
	_, tail, _ := strings.Cut(remotePath, ":")
	return path.Base(remotePath) == name || path.Base(tail) == name
}

func gitDirectorySupportsName(dir, name string) bool {
	dir = strings.TrimRight(strings.ReplaceAll(dir, "\\", "/"), "/")
	base := path.Base(dir)
	return base == name || strings.TrimSuffix(base, ".git") == name ||
		(base == ".git" && path.Base(path.Dir(dir)) == name)
}

func (t *transaction) backfillRepositoryNames() error {
	rows, err := t.rows("SELECT id FROM Repository")
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		rows, err = t.rows("SELECT alias FROM RepositoryAlias WHERE repository_id=? ORDER BY rowid", id)
		if err != nil {
			return err
		}
		var remote, first string
		for rows.Next() {
			var alias string
			rows.Scan(&alias)
			if strings.HasPrefix(alias, "remote:") && remote == "" {
				remote = strings.TrimPrefix(alias, "remote:")
			}
			if strings.HasPrefix(alias, "local:") && first == "" {
				_, first, _ = strings.Cut(strings.TrimPrefix(alias, "local:"), ":")
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		if _, err = t.exec("UPDATE Repository SET name=? WHERE id=?", repositoryName(remote, first), id); err != nil {
			return err
		}
	}
	return nil
}
