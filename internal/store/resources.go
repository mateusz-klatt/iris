package store

import (
	"cmp"
	"database/sql"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A shared resource is a name that one Execution at a time can reserve, in every project on the hub:
// a computer for heavy work, or a browser (ADR 056). The reservation is an explicit claim in one
// record without a checkout, so its fence, release, wake and end with the session are those of any
// claim. Each name is an alias of that record. So a name outlives its reservations, and names need
// no table of their own.

const (
	// resourcesAlias marks the record. It begins with outsidePrefix, because an older hub leaves a
	// record with such an alias out of its projects, of its merges and of a member's access. What
	// follows has a space, so it is no host's ID.
	resourcesAlias = outsidePrefix + "shared resources"
	resourcePrefix = "resource:"
	maxResources   = 100

	resourceSeconds    = 3600
	maxResourceSeconds = 4 * resourceSeconds
)

var resourceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)

// cleanResource folds a name and refuses what isn't one. A name reaches the context of every agent,
// so it can't hold a sentence.
func cleanResource(raw string) (string, error) {
	if len(raw) > 64 || !resourceName.MatchString(raw) {
		return "", fail("bad_request", "resource must have 1 to 64 characters: parts of a-z, 0-9, dot, underscore and hyphen that start with a letter or a digit, joined by a slash")
	}
	return strings.ToLower(raw), nil
}

// resourceKey is what a reservation and the waits for it compare. An Execution has one wait for each
// key, whatever the repository, so the key has to differ from the one of a file with the same name.
// No path in a repository begins with a slash.
func resourceKey(name string) string { return "/" + name }

func isResourceKey(key string) bool { return strings.HasPrefix(key, "/") }

// notResources is a query's condition that column doesn't name the record of the shared resources.
// No list of projects or claims shows that record, and no operation on a project finds it.
func notResources(column string) string {
	return column + "<>COALESCE((SELECT repository_id FROM RepositoryAlias WHERE alias='" + resourcesAlias + "'),'')"
}

// resourceNames lists every name, sorted, and the record that holds them. The record is "" until
// somebody has made the first name.
func (t *transaction) resourceNames() (repo string, names []string, err error) {
	rows, err := t.rows("SELECT repository_id,alias FROM RepositoryAlias WHERE alias=? OR alias GLOB 'resource:*' ORDER BY alias", resourcesAlias)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = rows.Close() }()
	names = []string{}
	for rows.Next() {
		var alias string
		rows.Scan(&repo, &alias)
		if name, ok := strings.CutPrefix(alias, resourcePrefix); ok {
			names = append(names, name)
		}
	}
	return repo, names, rows.Err()
}

// resourceNamed finds a name in the record. With create it makes a name that is unknown, and the
// record too if this is the first one.
func (t *transaction) resourceNamed(name string, create bool) (repo string, created bool, err error) {
	repo, names, err := t.resourceNames()
	if err != nil || slices.Contains(names, name) {
		return repo, false, err
	}
	if !create {
		return "", false, &Error{"unknown_resource", "no shared resource has this name", map[string]any{"resource": name, "known": names}}
	}
	if len(names) >= maxResources {
		return "", false, &Error{"too_large", fmt.Sprintf("at most %d shared resources can have a name", maxResources), map[string]any{"limit": "resource_limit"}}
	}
	if repo == "" {
		repo = id("rp_")
		// The sweep removes a record once it has been empty for long enough. This one is always empty, so
		// its clock starts at the end of time. That also keeps the names on an older hub.
		if _, err = t.exec("INSERT INTO Repository(id,case_policy,root_commit,name,empty_since_ms) VALUES(?,'sensitive','','',?)", repo, int64(math.MaxInt64)); err != nil {
			return "", false, err
		}
		if _, err = t.exec("INSERT INTO RepositoryAlias VALUES(?,?)", resourcesAlias, repo); err != nil {
			return "", false, err
		}
	}
	_, err = t.exec("INSERT INTO RepositoryAlias VALUES(?,?)", resourcePrefix+name, repo)
	return repo, true, err
}

// reservation is the live claim on a resource, or none.
func (t *transaction) reservation(repo, name string) ([]claim, error) {
	return t.queryClaims(claimsSQL+" AND c.path_key=?", repo, resourceKey(name))
}

func reserved(c claim, message string) *Error {
	return &Error{"conflict", message, map[string]any{"resource": c.Path, "holder": c.Holder, "host": c.Host, "expires_at": timestamp(c.Expiry)}}
}

// claimResource reserves a resource for the calling Execution, or starts the time of its reservation
// again from now. An Execution whose ancestor holds the resource is told so and gets no fence: it
// may work under that reservation and can't give it away. Anybody else is refused and waits.
func (t *transaction) claimResource(r Request) (map[string]any, error) {
	if t.scope != nil {
		return nil, fail("forbidden", "a member's computer can't reserve a shared resource")
	}
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	out, found, err := t.cached(e, r.Key, "claim_resource", r)
	if err != nil {
		return nil, err
	}
	if found {
		if out, err = t.replayExplicit(e, out); err != nil {
			return nil, err
		}
		// Another call can have started the time again since, also with a shorter one.
		var expiry sql.NullInt64
		err = t.row("SELECT expires_ms FROM Claim WHERE fence=?", out["fence"]).Scan(&expiry)
		out["expires_at"] = timestamp(expiry)
		return out, err
	}
	name, err := cleanResource(r.Resource)
	if err != nil {
		return nil, err
	}
	seconds := cmp.Or(r.TTLS, resourceSeconds)
	if seconds < 1 || seconds > maxResourceSeconds {
		return nil, fail("bad_request", fmt.Sprintf("ttl_s of a resource must be 1 to %d", maxResourceSeconds))
	}
	repo, created, err := t.resourceNamed(name, r.New)
	if err != nil {
		return nil, err
	}
	held, err := t.reservation(repo, name)
	if err != nil {
		return nil, err
	}
	out = map[string]any{"resource": name}
	if created {
		out["new"] = true
	}
	c := claim{Execution: e.ID, Epoch: t.s.epoch, Expiry: sql.NullInt64{Int64: t.s.clock.Now().Add(time.Duration(seconds) * time.Second).UnixMilli(), Valid: true}}
	switch {
	case len(held) == 0:
		if err = t.claimLimit(e, 1); err != nil {
			return nil, err
		}
		c.Fence, err = t.insertClaim(e, repo, "exact", name, resourceKey(name), "explicit", c.Expiry, claimLocation{})
	case held[0].Execution == e.ID:
		c.Fence, out["renewed"] = held[0].Fence, true
		err = t.renewReservation(repo, c, resourceKey(name))
	default:
		return t.reservedByAnother(e, held[0])
	}
	if err != nil {
		return nil, err
	}
	out["fence"], out["token"], out["expires_at"] = c.Fence, t.fenceToken(c), timestamp(c.Expiry)
	return out, t.remember(e, r.Key, "claim_resource", r, out)
}

// renewReservation gives the holder's claim its new end, and moves the waits on with it.
func (t *transaction) renewReservation(repo string, c claim, key string) error {
	if _, err := t.exec("UPDATE Claim SET expires_ms=? WHERE fence=?", c.Expiry, c.Fence); err != nil {
		return err
	}
	if _, err := t.exec("UPDATE Waiter SET expires_ms=MAX(expires_ms,?) WHERE repository_id=? AND path_key=?", waitUntil(c), repo, key); err != nil {
		return err
	}
	return t.refreshConsoles(repo)
}

// waitUntil is when a wait for a reserved resource ends: waitLimit after the reservation. A wait that
// lasted waitLimit from the refusal, as for a file, could end before a reservation of four hours.
func waitUntil(c claim) int64 { return c.Expiry.Int64 + waitLimit.Milliseconds() }

func (t *transaction) reservedByAnother(e execution, c claim) (map[string]any, error) {
	covered, err := t.descends(e.ID, c.Execution)
	if err != nil {
		return nil, err
	}
	if covered {
		return map[string]any{"resource": c.Path, "covered_by": c.Holder, "expires_at": timestamp(c.Expiry)}, nil
	}
	if err = t.waitTill(e, c.Repo, c.Key, "exact", "", waitUntil(c)); err != nil {
		return nil, err
	}
	// The refusal is returned after the commit, so the wait is kept.
	t.refused = reserved(c, "another session holds this resource; you get a notification when it is free")
	return nil, t.refreshConsoles(c.Repo)
}

// refreshConsoles tells the consoles about a change of a reservation that no trigger on Claim
// reports: its new end, and one more session that waits.
func (t *transaction) refreshConsoles(repo string) error {
	_, err := t.exec("INSERT INTO ConsoleRepositoryChange VALUES(?)", repo)
	return err
}

// removeResource removes a name that no session holds.
func (t *transaction) removeResource(r Request) (map[string]any, error) {
	name, err := cleanResource(r.Resource)
	if err != nil {
		return nil, err
	}
	repo, _, err := t.resourceNamed(name, false)
	if err != nil {
		return nil, err
	}
	held, err := t.reservation(repo, name)
	if err != nil {
		return nil, err
	}
	if len(held) > 0 {
		return nil, reserved(held[0], "a session holds this resource")
	}
	_, err = t.exec("DELETE FROM RepositoryAlias WHERE alias=?", resourcePrefix+name)
	return map[string]any{"resource": name}, err
}

// resourcesSQL lists every name with its live reservation, if there is one, and the number of sessions
// that wait for it. A wait ends after the reservation, so one is live here if its session is. The
// arguments are the time and connectorLiveArgs.
const resourcesSQL = `SELECT substr(n.alias,10),COALESCE(h.fence,0),COALESCE(h.execution_id,''),COALESCE(h.agent_id,''),COALESCE(h.holder,''),COALESCE(h.label,''),COALESCE(h.project,''),COALESCE(h.host_id,''),h.expires_ms,
 (SELECT COUNT(*) FROM Waiter w JOIN Execution x ON x.id=w.execution_id WHERE w.repository_id=n.repository_id AND w.path_key=h.path_key AND x.state='active')
 FROM RepositoryAlias n LEFT JOIN (SELECT c.fence,c.path,c.path_key,c.expires_ms,e.id AS execution_id,e.repository_id AS project,e.host_id,a.id AS agent_id,a.name AS holder,a.label
  FROM Claim c JOIN Execution e ON e.id=c.execution_id JOIN Agent a ON a.id=e.agent_id
  WHERE c.repository_id=(SELECT repository_id FROM RepositoryAlias WHERE alias='` + resourcesAlias + `') AND c.revoked_ms IS NULL AND c.expires_ms>? AND ` + connectorLiveSQL + `) h ON h.path=substr(n.alias,10)
 WHERE n.alias GLOB 'resource:*' ORDER BY n.alias`

// listResources shows every name, the free ones too. The fence is there for the Execution own, whose
// claim it is. With console it is there for all, beside the holder's IDs and project.
func (t *transaction) listResources(own string, console bool) ([]map[string]any, error) {
	live := t.connectorLiveArgs()
	rows, err := t.rows(resourcesSQL, append([]any{live[0]}, live...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	list := []map[string]any{}
	for rows.Next() {
		var name, execution, agent, holder, label, project, host string
		var fence int64
		var waiting int
		var expiry sql.NullInt64
		rows.Scan(&name, &fence, &execution, &agent, &holder, &label, &project, &host, &expiry, &waiting)
		item := map[string]any{"resource": name}
		list = append(list, item)
		if fence == 0 {
			continue
		}
		item["holder"], item["host"], item["expires_at"] = holder, host, timestamp(expiry)
		if waiting > 0 {
			item["waiting"] = waiting
		}
		if console {
			item["holder_id"], item["repository_id"] = agent, project
			putText(item, "holder_label", label)
		}
		if console || execution == own {
			item["fence"] = fence
		}
	}
	return list, rows.Err()
}

// addResources lists the resources for a session, if there are any. A member's computer can't reserve
// one and sees none, because the holders can be agents of projects that the member can't read.
func (t *transaction) addResources(out map[string]any, execution string) error {
	if t.scope != nil {
		return nil
	}
	list, err := t.listResources(execution, false)
	if len(list) > 0 {
		out["resources"] = list
	}
	return err
}
