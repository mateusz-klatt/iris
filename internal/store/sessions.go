package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// Request contains the version-one wire fields. Unknown client metadata is ignored.
type Request struct {
	WakeSuccessor            *hubclient.WakeProof `json:"wake_successor,omitempty"`
	CommonDir                string               `json:"common_dir"`
	Status                   map[string]string    `json:"status"`
	Scope                    *ShellScope          `json:"scope,omitempty"`
	StagedVerified           bool                 `json:"staged_verified,omitempty"`
	StagedChanged            []string             `json:"staged_changed,omitempty"`
	ReplyTo                  string               `json:"reply_to"`
	Q                        string               `json:"q"`
	Sort                     string               `json:"sort,omitempty"`
	Agent                    string               `json:"agent"`
	DryRun                   bool                 `json:"dry_run"`
	Before                   string               `json:"before"`
	CheckedAt                string               `json:"checked_at"`
	Wake                     hubclient.WakeReason `json:"wake,omitempty"`
	ShowWake                 bool                 `json:"-"`
	Platform                 string               `json:"platform,omitempty"`
	Clients                  []map[string]any     `json:"clients"`
	CurrentDamagedEndMarkers *int                 `json:"current_damaged_end_markers,omitempty"`
	EndMarkerScanIncomplete  *bool                `json:"end_marker_scan_incomplete,omitempty"`
	Client                   string               `json:"client"`
	SessionID                string               `json:"session_id"`
	Host                     string               `json:"host"`
	Cwd                      string               `json:"cwd"`
	Worktree                 string               `json:"worktree"`
	// WorktreeID names the worktree root by device and inode; another path to the same
	// directory is made the first path this host named for it (D6).
	WorktreeID string `json:"worktree_id"`
	// Receipt asks a fetch to keep its mail needing attention until Receipts confirm the response
	// arrived (ADR 010).
	Receipt          bool      `json:"receipt"`
	Receipts         []Receipt `json:"receipts"`
	RemoteURL        string    `json:"remote_url"`
	OriginFolder     string    `json:"origin_folder,omitempty"` // where this checkout was cloned from; see gitinfo.Repo
	RootCommit       string    `json:"root_commit"`
	Branch           string    `json:"branch"`
	ParentSessionID  string    `json:"parent_session_id"`
	ClientPID        int64     `json:"client_pid"`
	ClientPIDStartMS int64     `json:"client_pid_start_ms"`
	SingleSession    bool      `json:"single_session"`
	// Source is self-declared. Registration accepts hook, mcp, shim and watch; empty is a legacy
	// non-hook source.
	Source    string `json:"source"`
	Execution string `json:"execution"`
	// Exclude names an Execution a bind must skip: an MCP that had to register its own asks
	// past it for the session's hook's.
	Exclude string `json:"exclude"`
	// HandOver names the Execution that ending this one hands its unacknowledged mail to: the
	// session's hook's, when an MCP ends the Execution it had to register itself.
	HandOver    string `json:"hand_over"`
	ExecutionID string `json:"execution_id"`
	Generation  int64  `json:"generation"`

	// MalformedHostEncoding records a body host encoding that JSON decoding would replace.
	// Bound authorization rejects it only on routes that consume that selector.
	MalformedHostEncoding bool `json:"-"`

	// OmitSessionLists is the caller's HTTP response preference, independent of registration.
	OmitSessionLists bool `json:"-"`

	// AgentPrefix and AgentState filter a page of agents, with Agent as the exact name. AgentIDs, if
	// there are any, keep only those agents.
	AgentPrefix string   `json:"-"`
	AgentState  string   `json:"-"`
	AgentIDs    []string `json:"-"`
	// Compact asks ui_overview for active and unread agents only and omits repository alias lists (#778).
	Compact bool `json:"-"`

	// Connector selectors are supplied by the MCP transport after parsing its tool input.
	ConnectorIdentityOnly    bool           `json:"-"`
	ConnectorThreadOffset    int            `json:"-"`
	ConnectorAgentID         string         `json:"-"`
	ConnectorPathPrefix      string         `json:"-"`
	ConnectorClaimOrigin     string         `json:"-"`
	ConnectorAccountID       string         `json:"-"`
	ConnectorAccountRole     string         `json:"-"`
	ConnectorAccountDisabled *bool          `json:"-"`
	ConnectorEditRevision    int64          `json:"-"`
	ConnectorGrants          []ConsoleGrant `json:"-"`

	// ProcessBound asks the hub to avoid heartbeat recovery and check process
	// supersession during positive-generation shim registration for non-Codex executions.
	ProcessBound bool     `json:"-"`
	Key          string   `json:"key"`
	ToolCallID   string   `json:"tool_call_id"`
	Paths        []string `json:"paths"`
	RenameFrom   string   `json:"rename_from"`
	RenameTo     string   `json:"rename_to"`

	// DelegateExecutionID selects a delegate for invitation or release.
	DelegateExecutionID string `json:"delegate_execution_id,omitempty"`
	// Groups are a grouped touch's paths by the checkout each file lies in (ADR 033). It is left
	// out of every other request, so their retry hashes stay as before.
	Groups []ClaimGroup `json:"groups,omitempty"`
	// Checkout is the checkout of an explicit claim's path on the grouped route, whose Paths it
	// leaves out (ADR 033).
	Checkout *ClaimGroup `json:"checkout,omitempty"`
	Claims   []ClaimSpec `json:"claims,omitempty"`
	// Resource names a shared resource, and New lets the call make the name (ADR 056). Only the retry
	// hash of claim_resource includes them.
	Resource string   `json:"resource,omitempty"`
	New      bool     `json:"new,omitempty"`
	Kind     string   `json:"kind"`
	Path     string   `json:"path"`
	RepoWide bool     `json:"repo_wide"`
	TTLS     int64    `json:"ttl_s"`
	Fence    int64    `json:"fence"`
	All      bool     `json:"all"`
	Token    string   `json:"token"`
	To       []string `json:"to"`
	// MessageIDs are the messages a console showed and marks read. Only its two read actions use
	// them, and no retry hash includes them.
	MessageIDs []string `json:"message_ids,omitempty"`
	// ToYou keeps only the threads that hold mail naming the reading account (ADR 046).
	ToYou bool `json:"-"`
	// Unread keeps only the threads with mail that the reading account's console shows as unread.
	Unread bool `json:"-"`
	// People are the accounts a console send names (ADR 046). Only the route that carries them
	// sets it, so no other request can name a person, and no retry hash includes it.
	People []string `json:"-"`
	// VoteID, Options, ClosesInMinutes and Choice belong to votes (ADR 052). Only the retry hashes of
	// the vote operations include them.
	VoteID          string   `json:"vote_id,omitempty"`
	Options         []string `json:"options,omitempty"`
	ClosesInMinutes int64    `json:"closes_in_minutes,omitempty"`
	Choice          int      `json:"choice,omitempty"`
	// VoteState keeps only open or only closed votes in a person's list.
	VoteState     string `json:"-"`
	Subject       string `json:"subject"`
	Body          string `json:"body"`
	Attempt       int64  `json:"attempt"`
	Handled       bool   `json:"handled"`
	RepositoryID  string `json:"repository_id"`
	LastMessageID string `json:"last_message_id,omitempty"`
	// ClaimAutoScope is read only by the owner policy operation.
	ClaimAutoScope string `json:"claim_auto_scope,omitempty"`
	FromRepository string `json:"from_repository_id,omitempty"`
	IntoRepository string `json:"into_repository_id,omitempty"`
	// Aliases names the exact alias mappings an owner unalias removes from RepositoryID.
	Aliases    []string `json:"aliases,omitempty"`
	After      int64    `json:"after"`
	Limit      int      `json:"limit"`
	ConsumerID string   `json:"consumer_id"`
	Stream     string   `json:"stream"`
	// Attention asks an events read for the attention block (ADR 017). Codex's planned wake will
	// ask; a watch socket's own reads never do.
	Attention bool `json:"attention"`

	// RetryGeneration is an inclusive registration floor when Generation is zero. It does
	// not prove ownership of a recovering Execution.
	RetryGeneration int64 `json:"retry_generation,omitempty"`
	// PriorGeneration and PriorExecutionID are the exact proof required by post-window succession.
	PriorGeneration        int64  `json:"prior_generation,omitempty"`
	PriorExecutionID       string `json:"prior_execution_id,omitempty"`
	PriorShimPredecessorID string `json:"prior_shim_predecessor_id,omitempty"`
	// EndedThrough refuses registration or succession at or below a generation the client ended locally.
	EndedThrough int64 `json:"ended_through,omitempty"`
	// SuccessionProof opts a session, combined shell, bind, or heartbeat request into the stage 1b
	// succession_proof capability and classification fields (and allows bind or shim heartbeat to
	// attach to or renew a hookless succession child).
	SuccessionProof bool `json:"succession_proof,omitempty"`
	// SupersedeProcess asks an initial top-level hook registration on a positively classified
	// single-session process to end any other active session tree on that exact process in the
	// same transaction (ADR 036).
	SupersedeProcess bool `json:"supersede_process,omitempty"`

	// Label and Tone are the calling Agent's console presence (ADR 044). A nil
	// pointer leaves the stored value; a pointer to an empty string clears it.
	// Neither field is an address, and neither is copied into a v0.1.13 digest.
	Label *string `json:"label,omitempty"`
	Tone  *string `json:"tone,omitempty"`
}

// Receipt names one delivery a fetch returned, at the attempt that fetch gave it.
type Receipt struct {
	ID      string `json:"id"`
	Attempt int64  `json:"attempt"`
}

type execution struct {
	ID, AgentID, Repo, Host, Client, Session, Worktree, Branch, State, Name string
	Generation, Epoch, Deadline, PID, PIDStart, HookSeenMS                  int64
	Recovery                                                                sql.NullInt64
	Parent, PriorExecutionID, CreationSource, CreationProof                 sql.NullString
	Single, Heartbeat                                                       bool
	RetiredMailbox                                                          bool
	// Outside says e belongs to its host's context of sessions outside git (ADR 034).
	Outside bool
	// WorktreeKey identifies the registered checkout, when a directory ID is known.
	WorktreeKey string
}

const executionSelect = `SELECT e.id,e.agent_id,e.repository_id,e.host_id,e.client,e.session_id,e.worktree,e.branch,e.state,a.name,e.generation,e.boot_epoch,e.deadline_tick_ms,e.client_pid,e.client_pid_start_ms,e.hook_seen_ms,e.recovery_deadline,e.parent_id,e.prior_execution_id,e.creation_source,e.creation_proof,e.single_session,e.heartbeat_mode,a.retired_ms IS NOT NULL,COALESCE(e.worktree_key,''),EXISTS(SELECT 1 FROM RepositoryAlias o WHERE o.alias='outside:'||e.host_id AND o.repository_id=e.repository_id) FROM Execution e JOIN Agent a ON a.id=e.agent_id `

func (e *execution) fields() []any {
	return []any{&e.ID, &e.AgentID, &e.Repo, &e.Host, &e.Client, &e.Session, &e.Worktree, &e.Branch, &e.State, &e.Name, &e.Generation, &e.Epoch, &e.Deadline, &e.PID, &e.PIDStart, &e.HookSeenMS, &e.Recovery, &e.Parent, &e.PriorExecutionID, &e.CreationSource, &e.CreationProof, &e.Single, &e.Heartbeat, &e.RetiredMailbox, &e.WorktreeKey, &e.Outside}
}

func scanExecution(row interface{ Scan(...any) error }) (e execution, err error) {
	err = row.Scan(e.fields()...)
	return
}
func (e execution) isLive(epoch, tick int64) bool {
	return e.State == "active" && e.Epoch == epoch && !e.Recovery.Valid && e.Deadline > tick
}

func (t *transaction) live(ex string, generation int64) (execution, error) {
	e, err := scanExecution(t.row(executionSelect+"WHERE e.id=?", ex))
	if errors.Is(err, sql.ErrNoRows) {
		return e, fail("lost", "Execution is unknown; register the session again")
	}
	if err != nil {
		return e, err
	}
	if !e.isLive(t.s.epoch, t.s.clock.Tick()) || (generation != 0 && e.Generation != generation) {
		return e, fail("lost", "Execution lease or generation is lost; reattach the session")
	}
	return e, nil
}

// bound is what an Execution's binding tells its MCP server: its identity, classification,
// hook reachability, and worktree with the hub's capabilities, from which an explicit claim's path
// is placed in its checkout (ADR 033, ADR 039).
//
// An Execution outside git also says so, and its MCP server refuses a claim before it reads the
// filesystem (ADR 034).
func baseBound(e execution, caps []string) map[string]any {
	out := map[string]any{
		"execution_id":  e.ID,
		"generation":    e.Generation,
		"repository_id": e.Repo,
		"agent":         map[string]any{"id": e.AgentID, "name": e.Name},
		"session_id":    e.Session,
		"worktree":      e.Worktree,
		"capabilities":  caps,
	}
	if e.Outside {
		out["outside_git"] = true
	}
	return out
}

func boundWithHooks(e execution) map[string]any {
	out := baseBound(e, legacyCapabilities())
	out["hook_seen"] = e.HookSeenMS > 0
	return out
}

func bindBound(e execution, classified bool) map[string]any {
	if classified {
		return bound(e)
	}
	return boundWithHooks(e)
}

func bound(e execution) map[string]any {
	out := baseBound(e, shellCapabilities())
	out["hook_seen"] = e.HookSeenMS > 0
	out["prior_execution_id"] = nullableString(e.PriorExecutionID)
	out["creation_source"] = nullableString(e.CreationSource)
	out["creation_proof"] = nullableString(e.CreationProof)
	return out
}

var safePart = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func namePart(s string) string {
	s = strings.Trim(safePart.ReplaceAllString(s, "-"), "-")
	if len(s) > 64 {
		s = s[:64]
	}
	if s == "" {
		return "unknown"
	}
	return s
}

// scpRemote is git's scp-like form, as in git@host:owner/repo.git. It is not a URL.
var scpRemote = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):([^/].*)$`)

var defaultPorts = map[string]string{"https": "443", "http": "80", "ssh": "22", "git": "9418"}

// remoteAlias names a repository by host and path, so that one repository cloned over
// https on one machine and over ssh on another has one alias. It returns nothing for a
// host that may mean something different on another machine.
func remoteAlias(raw string) string {
	raw = strings.TrimSpace(gitinfo.StripRemoteCredentials(raw))
	var host, repoPath, port string
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		if u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "ssh" && u.Scheme != "git" {
			return ""
		}
		host, repoPath = u.Hostname(), u.Path
		// A non-default port can be a different service on the same host, so it stays
		// part of the identity. A default port is the same address written longer.
		if p := u.Port(); p != "" && p != defaultPorts[u.Scheme] {
			port = ":" + p
		}
	} else if m := scpRemote.FindStringSubmatch(raw); m != nil {
		host, repoPath = m[1], m[2]
	} else {
		return ""
	}
	host = strings.ToLower(host)
	if !strings.Contains(host, ".") || net.ParseIP(host) != nil || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".") {
		return ""
	}
	repoPath = strings.Trim(strings.TrimSuffix(strings.TrimRight(repoPath, "/"), ".git"), "/")
	if repoPath == "" {
		return ""
	}
	return "remote:" + host + port + "/" + repoPath
}

// cloneAlias names a checkout by its path and the address of its origin. Only an address that no other
// computer knows needs that, as that of a clone of a local folder (#986). What is later at the same path has
// another origin, or none.
func cloneAlias(r Request) string {
	if r.RemoteURL == "" || remoteAlias(r.RemoteURL) != "" {
		return ""
	}
	return cloneAt(r.Host, r.Worktree) + ":" + strconv.Quote(r.RemoteURL)
}

// cloneAt is how the alias of any clone at path begins, up to the colon before its origin.
func cloneAt(host, path string) string {
	return fmt.Sprintf("clone:%q:%q", host, strings.ReplaceAll(path, "\\", "/"))
}

// folderAliases are the aliases under which the hub knows the folder that a checkout was cloned from: a
// checkout, a git directory, or a checkout that only its linked worktrees have registered. The folder counts
// only with the address that it was read from, because the clone is remembered by that.
func folderAliases(r Request) []string {
	if r.OriginFolder == "" || cloneAlias(r) == "" {
		return nil
	}
	host := r.Host + ":"
	return []string{"local:" + host + r.OriginFolder, "gitdir:" + host + r.OriginFolder, "gitdir:" + host + strings.TrimSuffix(r.OriginFolder, "/") + "/.git"}
}

// localRepositoryAliases stay host-scoped, including machine-relative remotes.
func localRepositoryAliases(r Request) []string {
	local := "local:" + r.Host + ":" + strings.ReplaceAll(r.Worktree, "\\", "/")
	aliases := []string{local}
	if r.CommonDir != "" {
		aliases = append(aliases, "gitdir:"+r.Host+":"+strings.ReplaceAll(r.CommonDir, "\\", "/"))
	}
	return aliases
}

// checkoutRepositoryAlias records an unknown-root resolution's explicit local
// continuity, separately from historical path/gitdir aliases. Quoted fields keep
// colons, quotes and other path characters from changing the alias boundaries.
func checkoutRepositoryAlias(r Request) string {
	remote := remoteAlias(r.RemoteURL)
	if remote == "" {
		remote = "literal:" + gitinfo.StripRemoteCredentials(r.RemoteURL)
	}
	return fmt.Sprintf("checkout:%q:%q:%q:%q", r.Host, strings.ReplaceAll(r.Worktree, "\\", "/"), strings.ReplaceAll(r.CommonDir, "\\", "/"), remote)
}

// repositoryCandidate counts identities, not alias rows. A current root can
// distinguish historical roots, but neither row order nor an unknown root can
// distinguish two repositories at the same strength (D11, ADR 012).
func (t *transaction) repositoryCandidate(aliases []string, root string) (repo string, ambiguous bool, err error) {
	args := make([]any, len(aliases))
	for i, alias := range aliases {
		args[i] = alias
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(aliases)), ",")
	// A host's context of sessions outside git carries no git alias, and is never a candidate even
	// if one was learned for it before this release (ADR 034). Neither is a repository that has ended:
	// it has an alias only if a hub older than the handoffs has added one since (ADR 057).
	rows, err := t.rows("SELECT DISTINCT r.id,r.root_commit FROM RepositoryAlias a JOIN Repository r ON r.id=a.repository_id WHERE a.alias IN ("+marks+") AND "+isProject("r.id")+" AND NOT EXISTS (SELECT 1 FROM RepositoryAlias o WHERE o.repository_id=r.id AND o.alias GLOB 'outside:*')", args...)
	if err != nil {
		return "", false, err
	}
	var exact, unknown string
	var matches, count int
	for rows.Next() {
		var candidate, commit string
		rows.Scan(&candidate, &commit)
		count++
		if root == "" || commit == root {
			exact = candidate
			matches++
		}
		if commit == "" {
			unknown = candidate
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return "", false, err
	}
	if matches == 1 {
		return exact, false, nil
	}
	if matches > 1 || (unknown != "" && count > 1) {
		return "", true, nil
	}
	return unknown, false, nil
}

// resolveRepository finds the repository a checkout belongs to without allocating one. It
// answers "" when no existing repository is safe to choose, and says whether candidates were
// ambiguous, the remote's included.
func (t *transaction) resolveRepository(r Request) (repo string, ambiguous bool, err error) {
	if clone := cloneAlias(r); clone != "" {
		// A clone stays where its folder brought it, also for an older client, which doesn't name the folder.
		if repo, _, err = t.repositoryCandidate([]string{clone}, r.RootCommit); err != nil || repo != "" {
			return repo, false, err
		}
	}
	repo, ambiguous, err = t.repositoryCandidate(localRepositoryAliases(r), r.RootCommit)
	if err != nil {
		return "", false, err
	}
	if repo == "" && ambiguous && r.RootCommit == "" {
		if repo, _, err = t.repositoryCandidate([]string{checkoutRepositoryAlias(r)}, ""); err != nil {
			return "", false, err
		}
	}
	if repo != "" || ambiguous {
		return repo, ambiguous, nil
	}
	if remote := remoteAlias(r.RemoteURL); remote != "" {
		return t.repositoryCandidate([]string{remote}, r.RootCommit)
	}
	// A clone of a folder on the same host belongs to the folder's repository (#986).
	if folder := folderAliases(r); len(folder) > 0 {
		return t.repositoryCandidate(folder, r.RootCommit)
	}
	return "", false, nil
}

// repository resolves a registering checkout's repository, allocating one when none is safe
// to choose. An unknown-root allocation forced by ambiguous candidates is isolated (ADR 032):
// learning the shared aliases would make it one more candidate, so the next checkout there
// would be ambiguous and allocate again.
func (t *transaction) repository(r Request) (string, error) {
	repo, ambiguous, err := t.resolveRepository(r)
	if err != nil {
		return "", err
	}
	if repo == "" {
		repo = id("rp_")
		if _, err = t.exec("INSERT INTO Repository(id,case_policy,root_commit,name,empty_since_ms) VALUES(?,'folded',?,?,?)",
			repo, r.RootCommit, repositoryName(r.RemoteURL, r.Worktree), t.s.clock.Now().UnixMilli()); err != nil {
			return "", err
		}
		if ambiguous && r.RootCommit == "" {
			if _, err = t.exec("INSERT INTO RepositoryAlias VALUES(?,?)", isolatedAlias(repo), repo); err != nil {
				return "", err
			}
		}
	}
	return repo, t.adoptRepository(r, repo)
}

// isolatedAlias marks repo as isolated in the alias storage, as the checkout alias records
// continuity there (ADR 012). It names repo itself, so a merge that carries it into another
// repository leaves a mapping that marks nothing, and no lookup ever asks for it.
func isolatedAlias(repo string) string { return "isolated:" + repo }

// adoptRepository records what a resolution of r to repo learned: its aliases, or that it is a
// clone, and the checkout continuity of an unknown-root request.
func (t *transaction) adoptRepository(r Request, repo string) error {
	clone, err := t.isClone(r, repo)
	if err != nil {
		return err
	}
	if clone {
		_, err = t.exec("INSERT OR IGNORE INTO RepositoryAlias VALUES(?,?)", cloneAlias(r), repo)
	} else {
		err = t.rememberRepository(r, repo)
	}
	if err != nil {
		return err
	}
	// Registration and the commit guard resolve checkout continuity. A refresh
	// of an older active Execution must not redirect it after an observed rewrite.
	checkout := checkoutRepositoryAlias(r)
	if _, err = t.exec("DELETE FROM RepositoryAlias WHERE alias IN (?,?) AND repository_id<>?", checkout, cloneAlias(r), repo); err != nil {
		return err
	}
	if r.RootCommit == "" {
		_, err = t.exec("INSERT OR IGNORE INTO RepositoryAlias VALUES(?,?)", checkout, repo)
	}
	return err
}

// isClone says whether the repository knows r as a clone, or as one of its folders the one that r comes from.
// Such a clone teaches it neither its path nor its root: the path is often a scratch folder, where another
// project's checkout can be next, and a new history can begin in it (#986).
func (t *transaction) isClone(r Request, repo string) (clone bool, err error) {
	alias := cloneAlias(r)
	if alias == "" {
		return false, nil
	}
	known, _ := json.Marshal(append(folderAliases(r), alias)) // strings always encode
	err = t.row("SELECT EXISTS(SELECT 1 FROM RepositoryAlias WHERE repository_id=? AND alias IN (SELECT value FROM json_each(?)))", repo, string(known)).Scan(&clone)
	return clone, err
}

// learnFromCheckout lets an active Execution's own checkout teach its repository, unless it is a clone, or was
// one: by now another project's checkout can be at the clone's path (#986).
func (t *transaction) learnFromCheckout(r Request, e execution) error {
	clone, err := t.isClone(r, e.Repo)
	if err == nil && !clone {
		err = t.row("SELECT EXISTS(SELECT 1 FROM RepositoryAlias WHERE repository_id=?1 AND alias BETWEEN ?2||':' AND ?2||';')",
			e.Repo, cloneAt(e.Host, e.Worktree)).Scan(&clone)
	}
	if err != nil || clone {
		return err
	}
	return t.rememberRepository(r, e.Repo)
}

func learnedRepositoryAliases(r Request, member bool) (Request, []string) {
	// A member's token teaches the hub only where its own host keeps the repository.
	// Global aliases also place checkouts belonging to other hosts (ADR 051).
	if member {
		r.RemoteURL, r.RootCommit = "", ""
	}
	aliases := localRepositoryAliases(r)
	if remote := remoteAlias(r.RemoteURL); remote != "" {
		aliases = append(aliases, remote)
	}
	if r.RootCommit != "" {
		aliases = append(aliases, "root:"+r.RootCommit)
	}
	return r, aliases
}

// rememberRepository publishes newly learned identity for both a new session and
// a repeated registration of an existing Execution. It never changes a known root.
// An isolated repository takes no alias that another repository holds (ADR 032). A known
// root ends its isolation, and it then publishes its aliases as any repository does.
func (t *transaction) rememberRepository(r Request, repo string) error {
	r, aliases := learnedRepositoryAliases(r, t.scope != nil)
	if r.RootCommit != "" {
		if _, err := t.exec("UPDATE Repository SET root_commit=? WHERE id=? AND root_commit=''", r.RootCommit, repo); err != nil {
			return err
		}
		if _, err := t.exec("DELETE FROM RepositoryAlias WHERE alias=? AND repository_id=?", isolatedAlias(repo), repo); err != nil {
			return err
		}
	}
	var isolated int
	if err := t.row("SELECT COUNT(*) FROM RepositoryAlias WHERE alias=? AND repository_id=?", isolatedAlias(repo), repo).Scan(&isolated); err != nil {
		return err
	}
	learn := "INSERT OR IGNORE INTO RepositoryAlias VALUES(?1,?2)"
	if isolated != 0 {
		learn = "INSERT OR IGNORE INTO RepositoryAlias SELECT ?1,?2 WHERE NOT EXISTS (SELECT 1 FROM RepositoryAlias WHERE alias=?1 AND repository_id<>?2)"
	}
	for _, alias := range aliases {
		if _, err := t.exec(learn, alias, repo); err != nil {
			return err
		}
	}
	return nil
}

// resume renews a session and, after a hub restart, moves it into the current epoch.
func (t *transaction) resume(e *execution, strong bool) (int64, error) {
	lease := int64(900000)
	if e.Heartbeat || strong {
		lease = 60000
		e.Heartbeat = true
	}
	tick := t.s.clock.Tick()
	if _, err := t.exec("UPDATE Execution SET recovery_deadline=NULL,boot_epoch=?,deadline_tick_ms=?,lease_renewed_tick_ms=?,heartbeat_mode=? WHERE id=?", t.s.epoch, tick+lease, tick, e.Heartbeat, e.ID); err != nil {
		return 0, err
	}
	e.Epoch = t.s.epoch
	e.Recovery = sql.NullInt64{}
	e.Deadline = tick + lease
	// Rotate the numeric fence as well as the epoch: release accepts a fence
	// without a complete token, so retaining the number would admit zombies.
	if _, err := t.exec(`INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch,expires_ms,worktree_key,worktree_path,branch)
            SELECT execution_id,repository_id,kind,path,path_key,origin,?,expires_ms,worktree_key,worktree_path,branch FROM Claim
            WHERE execution_id=? AND revoked_ms IS NULL AND boot_epoch<>?`, t.s.epoch, e.ID, t.s.epoch); err != nil {
		return 0, err
	}
	_, err := t.exec("UPDATE Claim SET revoked_ms=? WHERE execution_id=? AND revoked_ms IS NULL AND boot_epoch<>?", t.s.clock.Now().UnixMilli(), e.ID, t.s.epoch)
	return lease, err
}

// session registers a session on the session route. A request that names no checkout at all is
// an older client's registration outside git (ADR 034, decision 2).
func (t *transaction) session(r Request) (map[string]any, error) {
	return t.register(r, outsideShape(r))
}

// register registers a session in its checkout's repository, or with outside in its host's
// context. An active Execution keeps its record either way: mail and claims never move silently,
// and nothing is learned across the two kinds (ADR 034, decisions 2 and 4).
func endedThroughRefusal(message string) error {
	return &Error{Code: "lost", Message: message, Details: map[string]any{"reason": "ended_through"}}
}

const (
	choiceASessionExistsSQL = "SELECT EXISTS(SELECT 1 FROM Execution WHERE host_id=? AND client=? AND session_id=? AND hook_seen_ms>0)"
	choiceAProcessExistsSQL = "SELECT EXISTS(SELECT 1 FROM Execution WHERE host_id=? AND client=? AND client_pid=? AND client_pid_start_ms=? AND hook_seen_ms>0)"
)

func isProcessDerivedSessionID(r Request) bool {
	return r.SessionID == "mcp-"+strconv.FormatInt(r.ClientPID, 10)+"-"+strconv.FormatInt(r.ClientPIDStartMS, 10)
}

// refuseChoiceA enforces ADR 035/039 Choice A over all retained hook history so a non-hook
// generation-zero registration cannot attach to or replace a session (or process-scoped session)
// after any hook has reached the hub.
func (t *transaction) refuseChoiceA(r Request) error {
	var seen bool
	if err := t.row(choiceASessionExistsSQL, r.Host, r.Client, r.SessionID).Scan(&seen); err != nil {
		return err
	}
	if seen {
		return fail("lost", "non-hook generation-zero registration cannot attach to or succeed a hook-registered session")
	}
	if r.ClientPID > 0 && r.ClientPIDStartMS > 0 && (r.SingleSession || isProcessDerivedSessionID(r)) {
		if err := t.row(choiceAProcessExistsSQL, r.Host, r.Client, r.ClientPID, r.ClientPIDStartMS).Scan(&seen); err != nil {
			return err
		}
		if seen {
			return fail("lost", "non-hook generation-zero registration cannot register over hook-registered process history")
		}
	}
	return nil
}

func (t *transaction) register(r Request, outside bool) (map[string]any, error) {
	if r.Client == "" || r.SessionID == "" || r.Host == "" || r.Cwd == "" {
		return nil, fail("bad_request", "client, session_id, host and cwd are required")
	}
	if r.RetryGeneration < 0 {
		return nil, fail("bad_request", "retry_generation cannot be negative")
	}
	if r.EndedThrough < 0 {
		return nil, fail("bad_request", "ended_through cannot be negative")
	}
	switch r.Source {
	case "", "hook", "mcp", "shim", "watch":
	default:
		return nil, fail("bad_request", "source must be empty for legacy clients, hook, mcp, shim or watch")
	}
	if r.Worktree == "" {
		r.Worktree = r.Cwd
	}
	// Nothing is learned from a checkout that the token may not write to (ADR 051), unless the session
	// has its place there. It can have it elsewhere: an agent's shell can stand in such a checkout.
	writable, err := t.writableCheckout(r)
	if err != nil {
		return nil, err
	}
	if writable {
		if err := t.canonicalWorktree(&r); err != nil {
			return nil, err
		}
		// A hook reads the checkout for each event. The other sources can repeat what they read once,
		// and a session outside git has read no checkout, even where its directory is one.
		if r.Source == "hook" && !outside {
			if err := t.observeBranch(r.Host, "", r.WorktreeID, r.Worktree, r.Branch); err != nil {
				return nil, err
			}
		}
	}
	e, err := scanExecution(t.row(executionSelect+"WHERE e.host_id=? AND e.client=? AND e.session_id=? AND e.state='active'", r.Host, r.Client, r.SessionID))
	if err == nil {
		if err := t.scope.requireWrite(e.Repo); err != nil {
			return nil, err
		}
		if r.Generation != 0 && e.Generation != r.Generation {
			return nil, fail("lost", "session generation no longer exists")
		}
		if r.EndedThrough > 0 && e.Generation <= r.EndedThrough {
			return nil, endedThroughRefusal("active session is at or below the ended generation")
		}
		// The active row itself provides retained history at or above the floor.
		if r.Generation == 0 && e.Generation < r.RetryGeneration {
			return nil, fail("lost", "active session is below the retry generation floor")
		}
		if e.Recovery.Valid && r.Generation != e.Generation {
			return nil, fail("lost", "recovery requires the prior session generation")
		}
		if r.Source != "hook" && isHooklessSuccessionChild(e) {
			return nil, fail("lost", "non-hook registration cannot attach to a hookless succession child")
		}
		if r.Generation == 0 && r.Source != "hook" {
			if err := t.refuseChoiceA(r); err != nil {
				return nil, err
			}
		}
		if r.Source == "shim" && r.Generation != 0 {
			if e.HookSeenMS == 0 {
				return nil, fail("lost", "reattach requires a hook-registered session")
			}
			processBound := r.ProcessBound && e.Client != "codex"
			if processBound && (r.ClientPID <= 0 || r.ClientPIDStartMS <= 0) ||
				(r.ClientPID != 0 || r.ClientPIDStartMS != 0) && (e.PID != r.ClientPID || e.PIDStart != r.ClientPIDStartMS) {
				return nil, fail("lost", "session belongs to another client process")
			}
			if processBound {
				if err := t.checkProcessSuperseded(e); err != nil {
					return nil, err
				}
			}
		}
		var hookAncestor int64
		if r.Source == "hook" && r.SuccessionProof && r.Generation == 0 && r.PriorShimPredecessorID != "" &&
			e.CreationSource.String == "shim" && e.CreationProof.String == "shim_succession" {
			hookAncestor, err = t.verifyHookRepair(e, r)
			if err != nil {
				return nil, err
			}
		}
		// A hook reports the checkout of the event it saw, which can be another repository: a
		// submodule, or another project the agent ran a command in. Its root and aliases describe
		// that checkout, not this Execution's, so they are checked and learned only from the
		// Execution's own worktree (ADR 032). The Execution and its lease carry on either way.
		if !outside && !e.Outside && r.Worktree == e.Worktree {
			var root string
			if err := t.row("SELECT root_commit FROM Repository WHERE id=?", e.Repo).Scan(&root); err != nil {
				return nil, err
			}
			if root != "" && r.RootCommit != "" && root != r.RootCommit {
				return nil, fail("conflict", "this active Execution belongs to another repository history; end the session or ask the owner to repair the split with iris admin merge")
			}
			if err := t.learnFromCheckout(r, e); err != nil {
				return nil, err
			}
			if _, err := t.adoptExecutionKey(&e, r.Worktree, r.WorktreeID); err != nil {
				return nil, err
			}
		}
		// A hook speaks for the client process that runs the session now. A session resumed in a
		// new process within its lease, after an exit without SessionEnd, keeps its Execution,
		// which must then name the new process, or a lookup by that process finds nothing and its
		// MCP server registers a fallback instead (D6). Only a hook with a whole process identity
		// rewrites it, and the newest hook wins; a shim, watch or MCP registration never does.
		if r.Source == "hook" && r.ClientPID > 0 && r.ClientPIDStartMS > 0 && (e.PID != r.ClientPID || e.PIDStart != r.ClientPIDStartMS || e.Single != r.SingleSession) {
			if _, err := t.exec("UPDATE Execution SET client_pid=?,client_pid_start_ms=?,single_session=? WHERE id=?", r.ClientPID, r.ClientPIDStartMS, r.SingleSession, e.ID); err != nil {
				return nil, err
			}
			e.PID, e.PIDStart, e.Single = r.ClientPID, r.ClientPIDStartMS, r.SingleSession
		}
		lease, err := t.resume(&e, r.Source == "shim" || r.Source == "watch" || r.Source == "mcp")
		if err != nil {
			return nil, err
		}
		if r.Source == "hook" {
			e.HookSeenMS = t.s.clock.Now().UnixMilli()
		}
		out, err := t.sessionResponse(e, lease, r.SuccessionProof, r.OmitSessionLists)
		if hookAncestor > 0 && err == nil {
			out["hook_ancestor_generation"] = hookAncestor
		}
		return out, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err := t.refuseSupersededAntigravityChild(r, writable && !outside); err != nil {
		return nil, err
	}
	if r.Generation != 0 {
		return nil, fail("lost", "expired generations cannot be revived")
	}
	previous, err := scanExecution(t.row(executionSelect+"WHERE e.host_id=? AND e.client=? AND e.session_id=? ORDER BY e.generation DESC LIMIT 1", r.Host, r.Client, r.SessionID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	generation := previous.Generation + 1
	if previous.State == "ended" && r.Source != "hook" {
		return nil, fail("lost", "non-hook generation-zero registration cannot succeed an ended session")
	}
	if isHooklessSuccessionChild(previous) && r.Source != "hook" {
		return nil, fail("lost", "non-hook generation-zero registration cannot succeed a hookless succession child")
	}
	if r.Source != "hook" {
		if err := t.refuseChoiceA(r); err != nil {
			return nil, err
		}
	}
	if r.EndedThrough > 0 && (previous.Generation < r.EndedThrough || generation <= r.EndedThrough) {
		return nil, endedThroughRefusal("session history cannot advance beyond the ended generation")
	}
	if r.RetryGeneration > 0 && (previous.Generation < r.RetryGeneration || generation < r.RetryGeneration) {
		return nil, fail("lost", "session history is below the retry generation floor")
	}
	if err := t.refuseStaleProcessSession(r); err != nil {
		return nil, err
	}
	superseded, err := t.supersedeProcess(r)
	if err != nil {
		return nil, err
	}
	place, err := t.lostPlace(previous, r, outside)
	if err != nil {
		return nil, err
	}
	var repo, worktreeKey string
	switch {
	case place != nil:
		// The request describes the checkout the shell stood in, so nothing is learned from it.
		repo, worktreeKey, r.Worktree, r.Branch = place.Repo, place.WorktreeKey, place.Worktree, place.Branch
		err = t.scope.requireWrite(repo)
	case outside:
		repo, err = t.outsideContext(r.Host)
	case !writable:
		err = t.scope.requireWrite("")
	default:
		repo, err = t.repository(r)
	}
	if err != nil {
		return nil, err
	}
	// Prefer the session's own mailbox so the order of resumption does not assign its mail
	// to another session. A retired mailbox requires a new Agent in an unoccupied slot.
	agent, retired, err := t.priorAgent(r, repo)
	if err != nil {
		return nil, err
	}
	if agent == "" && !retired {
		agent, err = t.reusableSupersededAgent(superseded, repo, r.Worktree)
		if err != nil {
			return nil, err
		}
	}
	if agent == "" {
		agent, err = t.slotAgent(repo, r.Host, r.Client, r.Worktree, retired)
		if err != nil {
			return nil, err
		}
	}
	var parent any
	if r.ParentSessionID != "" {
		var parentID string
		if err = t.row("SELECT id FROM Execution WHERE host_id=? AND client=? AND session_id=? AND repository_id=? AND state='active'", r.Host, r.Client, r.ParentSessionID, repo).Scan(&parentID); err != nil {
			return nil, absent(err, "bad_request", "parent session is not active in this repository")
		}
		parent = parentID
	}
	lease := int64(900000)
	heartbeat := r.Source == "shim" || r.Source == "watch" || r.Source == "mcp"
	if heartbeat {
		lease = 60000
	}
	ex := id("ex_")
	tick := t.s.clock.Tick()
	if place == nil {
		if worktreeKey, err = t.ensureWorktreeKey(r.Host, r.WorktreeID); err != nil {
			return nil, err
		}
	}
	priorID, creationSource, creationProof := creationProvenance(previous, r)
	_, err = t.exec(`INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,deadline_tick_ms,lease_renewed_tick_ms,state,parent_id,client_pid,client_pid_start_ms,single_session,heartbeat_mode,prior_execution_id,creation_source,creation_proof,worktree_key) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,'active',?,?,?,?,?,?,?,?,NULLIF(?,''))`, ex, agent, repo, r.Host, r.Client, r.SessionID, generation, r.Worktree, r.Branch, t.s.epoch, tick+lease, tick, parent, r.ClientPID, r.ClientPIDStartMS, r.SingleSession, heartbeat, priorID, creationSource, creationProof, worktreeKey)
	if err != nil {
		return nil, err
	}
	t.insertedExecution = ex
	e, err = scanExecution(t.row(executionSelect+"WHERE e.id=?", ex))
	if err != nil {
		return nil, err
	}
	t.generationChanged(previous, e, r)
	if r.Source == "hook" {
		e.HookSeenMS = t.s.clock.Now().UnixMilli()
	}
	return t.sessionResponse(e, lease, r.SuccessionProof, r.OmitSessionLists)
}
func (t *transaction) sessionResponse(e execution, lease int64, classified, omitLists bool) (map[string]any, error) {
	out := baseBound(e, legacyCapabilities())
	if classified {
		out = bound(e)
	}
	out["handle"] = e.ID
	out["lease_ms"] = lease
	if !omitLists {
		peers, err := t.agents(e.Repo, false)
		if err != nil {
			return nil, err
		}
		claims, err := t.claims(e.Repo)
		if err != nil {
			return nil, err
		}
		addSessionLists(out, e.Name, peers, claims)
		if classified {
			if err = t.addResources(out, e.ID); err != nil {
				return nil, err
			}
		}
	}
	unread, err := t.unreadMail(e.AgentID)
	if err != nil {
		return nil, err
	}
	out["unread"] = unread
	attention, err := t.attention(e)
	if err != nil {
		return nil, err
	}
	out["attention"] = attention
	return out, nil
}
func (t *transaction) bind(r Request) (map[string]any, error) {
	if r.WakeSuccessor != nil {
		return t.bindWakeSuccessor(r)
	}
	if r.Execution != "" {
		e, err := t.live(r.Execution, 0)
		if err != nil {
			return nil, err
		}
		if e.Client != r.Client || e.Host != r.Host {
			return nil, fail("unbound", "handle does not match this client and host")
		}
		if isHooklessSuccessionChild(e) && !r.SuccessionProof {
			return nil, fail("lost", "hookless succession child requires succession_proof opt-in")
		}
		return bindBound(e, r.SuccessionProof), nil
	}
	query := executionSelect + "WHERE e.client=? AND e.host_id=? AND e.state='active' AND e.recovery_deadline IS NULL AND e.boot_epoch=? AND e.deadline_tick_ms>?"
	args := []any{r.Client, r.Host, t.s.epoch, t.s.clock.Tick()}
	combined := r.SessionID != "" && (r.ClientPID != 0 || r.ClientPIDStartMS != 0)
	if combined {
		// A session and its client process together (ADR 030): every constraint applies, and an
		// incomplete process identity is refused rather than looked up by session alone. Only
		// an Execution a hook registered for a single-session process matches, never an MCP-only
		// fallback.
		if r.ClientPID <= 0 || r.ClientPIDStartMS <= 0 {
			return nil, fail("bad_request", "a session lookup by client process needs a positive client_pid and client_pid_start_ms")
		}
		query += " AND e.session_id=? AND e.client_pid=? AND e.client_pid_start_ms=? AND e.single_session=1 AND e.hook_seen_ms>0"
		args = append(args, r.SessionID, r.ClientPID, r.ClientPIDStartMS)
	} else if r.SessionID != "" {
		query += " AND e.session_id=?"
		args = append(args, r.SessionID)
	} else {
		if r.ClientPID <= 0 || r.ClientPIDStartMS <= 0 {
			return nil, fail("unbound", "provide a session id or explicit execution handle")
		}
		// A process positively known to host one session, or one top-level session, as a
		// Claude process does: its subagents register with a parent and do not compete. A
		// process that multiplexes sessions is never matched this way (D6).
		query += " AND e.client_pid=? AND e.client_pid_start_ms=? AND ((e.single_session=1 AND (e.client<>'antigravity' OR e.parent_id IS NULL)) OR (e.parent_id IS NULL AND e.client IN ('claude')))"
		args = append(args, r.ClientPID, r.ClientPIDStartMS)
	}
	if r.Exclude != "" {
		query += " AND e.id<>?"
		args = append(args, r.Exclude)
	}
	rows, err := t.rows(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var matches []execution
	for rows.Next() {
		var e execution
		rows.Scan(e.fields()...)
		matches = append(matches, e)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, fail("unbound", "no positive binding; provide the SessionStart execution handle")
	}
	if len(matches) > 1 {
		return nil, fail("ambiguous", "multiple sessions match; provide an explicit execution handle")
	}
	if err = t.scope.requireWrite(matches[0].Repo); err != nil {
		return nil, err
	}
	if isHooklessSuccessionChild(matches[0]) && !r.SuccessionProof {
		return nil, fail("lost", "hookless succession child requires succession_proof opt-in")
	}
	out := bindBound(matches[0], r.SuccessionProof)
	if combined {
		// Only this branch says so. A hub from before it takes such a request by session alone
		// and answers without this field, which the asking client must refuse.
		out["match"] = "process_session"
	}
	return out, nil
}

func (t *transaction) heartbeat(r Request) (map[string]any, error) {
	if r.Source != "hook" && r.Source != "shim" && r.Source != "watch" {
		return nil, fail("bad_request", "unknown heartbeat source")
	}
	strong := r.Source != "hook"
	// A shim can reattach an idle session after a restart using its cached Execution and generation.
	e, err := scanExecution(t.row(executionSelect+"WHERE e.id=?", r.ExecutionID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil && e.State == "active" && e.Recovery.Valid && e.Generation == r.Generation {
		claudeFallback := r.Source == "shim" && isClaudeMCPFallback(e)
		if r.SuccessionProof && e.Client != "codex" && (r.ProcessBound || e.Single && !isHooklessSuccessionChild(e)) && !claudeFallback {
			return nil, fail("lost", "process-bound recovery requires positive-generation shim registration")
		}
		if err := allowHooklessHeartbeat(e, r); err != nil {
			return nil, err
		}
		lease, err := t.resume(&e, strong)
		if err != nil {
			return nil, err
		}
		t.reportWake(e, r)
		return t.sessionResponse(e, lease, r.SuccessionProof, r.OmitSessionLists)
	}
	if e, err = t.live(r.ExecutionID, r.Generation); err != nil {
		return nil, err
	}
	if err := allowHooklessHeartbeat(e, r); err != nil {
		return nil, err
	}
	lease := int64(900000)
	if e.Heartbeat || strong {
		strong, lease = true, 60000
	}
	tick := t.s.clock.Tick()
	if _, err = t.exec("UPDATE Execution SET deadline_tick_ms=?,lease_renewed_tick_ms=?,heartbeat_mode=? WHERE id=?", tick+lease, tick, strong, e.ID); err != nil {
		return nil, err
	}
	if r.Source == "watch" {
		// The session's monitor is alive, so its hooks need not repeat what it says (A4).
		err = t.watchSeen(e.ID)
	}
	// Keep un-opted heartbeat replies byte-compatible with v0.1.15 clients so BeatOne and
	// Refresh never absorb hook_seen or alter D9 recovery behavior.
	out := baseBound(e, legacyCapabilities())
	if r.SuccessionProof {
		out = bound(e)
	}
	out["lease_ms"] = lease
	t.reportWake(e, r)
	return out, err
}
func (t *transaction) end(r Request) (map[string]any, error) {
	e, err := scanExecution(t.row(executionSelect+"WHERE e.id=?", r.ExecutionID))
	if err != nil {
		return nil, absent(err, "lost", "unknown Execution")
	}
	if e.Generation != r.Generation {
		return nil, fail("lost", "wrong generation")
	}
	// Revoke accepted credentials and pending invitations even if an older hub already
	// ended this generation. If the end is refused below, the deletion rolls back.
	if _, err := t.exec("DELETE FROM ClaimDelegation WHERE delegate_execution_id=?", r.ExecutionID); err != nil {
		return nil, err
	}
	if e.State == "ended" {
		return map[string]any{}, nil
	}
	recoveringFallback := r.HandOver != "" && e.State == "active" && e.Recovery.Valid && isClaudeMCPFallback(e)
	if !e.isLive(t.s.epoch, t.s.clock.Tick()) && !recoveringFallback {
		return nil, fail("lost", "Execution lease or generation is lost; reattach the session")
	}
	if r.HandOver != "" {
		if err = t.handOver(e, r.HandOver); err != nil {
			return nil, err
		}
	}
	return map[string]any{}, t.endExecutions([]string{r.ExecutionID})
}

// handOver moves from's agent's unacknowledged mail to the agent of the live Execution to, and
// wakes it. Only an Execution an MCP registered may hand over, and only to the one the client
// process rung finds for it: top-level, of the same host, client, process id and start time, and
// another agent's, since mail handed to its own mailbox would be settled as a copy and lost.
// An MCP that had to register its own does this when it moves to the session's hook's, so mail
// sent to the stray mailbox in the meantime is not stranded (D6).
func (t *transaction) handOver(from execution, to string) error {
	if t.boundHost != "" {
		if err := t.authorizeMachineActor(to); err != nil {
			return err
		}
	}
	dst, err := t.live(to, 0)
	if err != nil {
		var domain *Error
		if !errors.As(err, &domain) {
			return err
		}
	}
	if err == nil && dst.Client != "human" {
		machineUseFrom(t.ctx).observeHost(dst.Host)
	}
	if err != nil || !from.Heartbeat || from.PID <= 0 || dst.Host != from.Host || dst.Client != from.Client ||
		dst.PID != from.PID || dst.PIDStart != from.PIDStart || dst.Parent.Valid || dst.AgentID == from.AgentID {
		return fail("bad_request", "mail can be handed only from an MCP's own Execution to its client process's session")
	}
	// A message sent to both mailboxes is already the destination's: the stray copy is settled
	// rather than moved onto it, which the one-delivery-per-recipient rule forbids.
	rows, err := t.rows(`SELECT d.id,d.message_id,COALESCE(o.id,''),EXISTS(SELECT 1 FROM Ack WHERE delivery_id=o.id AND duplicate_of IS NOT NULL)
 FROM Delivery d LEFT JOIN Delivery o ON o.message_id=d.message_id AND o.recipient_agent_id=?
 WHERE d.recipient_agent_id=? AND d.id NOT IN (SELECT delivery_id FROM Ack)`, dst.AgentID, from.AgentID)
	if err != nil {
		return err
	}
	type stray struct {
		id, message, kept string
		settled           bool
	}
	var all []stray
	for rows.Next() {
		var d stray
		rows.Scan(&d.id, &d.message, &d.kept, &d.settled)
		all = append(all, d)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, d := range all {
		arrives := d.id
		if d.kept != "" {
			if err = t.settleDuplicate(d.id, d.message, d.kept, from.ID); err != nil {
				return err
			}
			if !d.settled {
				continue
			}
			// An earlier handover had settled the destination's copy too, for one in another
			// mailbox. Nobody has acknowledged that copy, so it opens again and arrives now.
			// Without this the message would be settled everywhere and read nowhere.
			if _, err = t.exec("DELETE FROM Ack WHERE delivery_id=?", d.kept); err != nil {
				return err
			}
			arrives = d.kept
		}
		if _, err = t.exec("UPDATE Delivery SET recipient_agent_id=?,execution_id=NULL,attention=1,receipt_due_ms=NULL WHERE id=?", dst.AgentID, arrives); err != nil {
			return err
		}
		if err = t.event(dst.AgentID, "", "inbox_changed", arrives); err != nil {
			return err
		}
	}
	return t.handOverVotes(from.AgentID, dst.AgentID)
}

// settleDuplicate settles a mailbox's copy of a message whose reader has the message in another
// delivery, kept. Nobody acknowledged that copy, so its Ack names kept, and a receipt gives both
// the state of kept (ADR 005). A copy that an earlier handover settled for this one now names kept
// too, so a duplicate never names another duplicate.
func (t *transaction) settleDuplicate(delivery, message, kept, execution string) error {
	for _, q := range []struct {
		sql  string
		args []any
	}{
		// An Ack names an attempt above zero, and settling counts as one.
		{"UPDATE Delivery SET execution_id=?,attempt=MAX(attempt,1),attention=0,receipt_due_ms=NULL WHERE id=?", []any{execution, delivery}},
		{"INSERT INTO Ack(delivery_id,execution_id,attempt,acked_ms,duplicate_of) SELECT id,execution_id,attempt,?,? FROM Delivery WHERE id=?", []any{t.s.clock.Now().UnixMilli(), kept, delivery}},
		{"UPDATE Ack SET duplicate_of=? WHERE duplicate_of=? AND delivery_id IN (SELECT id FROM Delivery WHERE message_id=?)", []any{kept, delivery, message}},
	} {
		if _, err := t.exec(q.sql, q.args...); err != nil {
			return err
		}
	}
	return nil
}
func (t *transaction) agents(repo string, showWake bool) ([]map[string]any, error) {
	rows, err := t.rows(`SELECT a.id,a.name,a.client,a.worktree,COALESCE(e.branch,''),COALESCE(e.state,'offline'),COALESCE(e.id,''),COALESCE(e.hook_seen_ms,0),e.recovery_deadline IS NULL,`+expectsSuccessorWakeReport+` FROM Agent a LEFT JOIN Execution e ON e.id=(SELECT id FROM Execution WHERE agent_id=a.id ORDER BY rowid DESC LIMIT 1) WHERE a.repository_id=? AND a.retired_ms IS NULL ORDER BY a.name`, repo)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []map[string]any{}
	for rows.Next() {
		var a, n, c, w, b, s, ex string
		var hookSeen int64
		var wakeLive, expectsReport bool
		rows.Scan(&a, &n, &c, &w, &b, &s, &ex, &hookSeen, &wakeLive, &expectsReport)
		row := map[string]any{"id": a, "name": n, "client": c, "worktree": w, "branch": b, "state": s}
		if showWake {
			t.addPeerWake(row, c, s, ex, hookSeen, wakeLive, expectsReport)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
func timestamp(ms sql.NullInt64) any {
	if !ms.Valid {
		return nil
	}
	return time.UnixMilli(ms.Int64).UTC().Format(time.RFC3339Nano)
}

// priorAgent finds the newest available mailbox used by this session here. If the newest
// matching Execution's mailbox was retired, registration must allocate a new one.
func (t *transaction) priorAgent(r Request, repo string) (agent string, retired bool, err error) {
	err = t.row(`WITH history AS (
 SELECT a.id,a.retired_ms,e.generation FROM Execution e JOIN Agent a ON a.id=e.agent_id
 WHERE e.host_id=? AND e.client=? AND e.session_id=? AND e.repository_id=? AND a.worktree=?
 ), newest AS (SELECT retired_ms IS NOT NULL AS retired FROM history ORDER BY generation DESC LIMIT 1)
 SELECT COALESCE(h.id,''),newest.retired FROM newest LEFT JOIN history h
 ON NOT newest.retired AND h.retired_ms IS NULL
 AND NOT EXISTS (SELECT 1 FROM Execution x WHERE x.agent_id=h.id AND x.state='active')
 ORDER BY h.generation DESC LIMIT 1`, r.Host, r.Client, r.SessionID, repo, r.Worktree).Scan(&agent, &retired)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return agent, retired, err
}

// slotAgent reuses an idle mailbox when permitted, or creates one in the first unoccupied slot.
// Retired mailboxes still reserve their names for history.
func (t *transaction) slotAgent(repo, host, client, worktree string, fresh bool) (string, error) {
	for slot := 1; ; slot++ {
		var agent string
		var reserved bool
		err := t.row(`SELECT a.id,? OR EXISTS (SELECT 1 FROM Execution e WHERE e.agent_id=a.id AND e.state='active')
 FROM Agent a WHERE a.repository_id=? AND a.host=? AND a.client=? AND a.worktree=? AND a.slot=? AND a.retired_ms IS NULL`,
			fresh, repo, host, client, worktree, slot).Scan(&agent, &reserved)
		if errors.Is(err, sql.ErrNoRows) {
			agent = id("ag_")
			name := namePart(client) + "-" + namePart(host) + "-" + namePart(path.Base(strings.ReplaceAll(worktree, "\\", "/")))
			if slot > 1 {
				name += fmt.Sprintf("-%d", slot)
			}
			var duplicate int
			if err = t.row("SELECT COUNT(*) FROM Agent WHERE name=?", name).Scan(&duplicate); err != nil {
				return "", err
			}
			if duplicate > 0 {
				name += "-" + strings.TrimPrefix(agent, "ag_")[:8]
			}
			_, err = t.exec("INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot) VALUES(?,?,?,?,?,?,?)", agent, name, repo, host, client, worktree, slot)
			return agent, err
		}
		if err != nil || !reserved {
			return agent, err
		}
	}
}

// hooksSeen is, for each client on host, when its hooks last reached the hub, or nothing for a
// client whose hooks never did. iris doctor shows it as the client's last hook. Windows and WSL on
// one computer can share a host name, so with a platform it leaves out the sessions of the other
// one, which their folder tells. A session without a folder can be on either and counts for both.
func (t *transaction) hooksSeen(host, platform string) (map[string]any, error) {
	if host == "" {
		return nil, fail("bad_request", "host is required")
	}
	rows, err := t.rows(`SELECT client,MAX(hook_seen_ms) FROM Execution WHERE host_id=?1 AND hook_seen_ms>0
 AND (?2='' OR worktree='' OR (worktree GLOB '[A-Za-z]:*' OR replace(substr(worktree,1,2),'\','/')='//')=(?2='windows')) GROUP BY client`, host, platform)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	clients := map[string]any{}
	for rows.Next() {
		var client string
		var ms int64
		rows.Scan(&client, &ms)
		clients[client] = timestamp(sql.NullInt64{Int64: ms, Valid: true})
	}
	return map[string]any{"clients": clients}, rows.Err()
}

// canonicalWorktree makes r's worktree the path this host first named for that directory, and
// its cwd the same place under it, when r names the directory by device and inode. A bind
// mount or a symlink reaches one directory by two paths, and keyed on the path alone it was two
// worktrees and two agents for one session (D6). A remount or a reboot can give a device and
// inode to another directory, so only a path of the same repository, by remote and root
// commit, folds into the first one; another repository under that id replaces it. Without an
// id, as from an older client or on Windows, the path stands, as before.
func (t *transaction) canonicalWorktree(r *Request) error {
	known, err := t.knownWorktree(r)
	if err != nil || known {
		return err
	}
	_, err = t.exec("INSERT OR REPLACE INTO WorktreeAlias(host_id,worktree_id,worktree,remote_url,root_commit) VALUES(?,?,?,?,?)", r.Host, r.WorktreeID, r.Worktree, r.RemoteURL, r.RootCommit)
	return err
}

// knownWorktree is canonicalWorktree without the write. It is false for a directory that the hub
// has yet to name.
func (t *transaction) knownWorktree(r *Request) (bool, error) {
	if r.WorktreeID == "" || r.Host == "" || r.Worktree == "" {
		return true, nil
	}
	var first, remote, root string
	err := t.row("SELECT worktree,remote_url,root_commit FROM WorktreeAlias WHERE host_id=? AND worktree_id=?", r.Host, r.WorktreeID).Scan(&first, &remote, &root)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (remote != r.RemoteURL || root != r.RootCommit)) {
		return false, nil
	}
	if err != nil || first == r.Worktree {
		return true, err
	}
	if rest, ok := strings.CutPrefix(r.Cwd, r.Worktree); ok && (rest == "" || rest[0] == '/' || rest[0] == '\\') {
		r.Cwd = first + rest
	}
	r.Worktree = first
	return true, nil
}
