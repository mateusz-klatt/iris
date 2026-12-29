package store

import (
	"maps"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

const wakeReportTTL = 60000 // one shim lease, in monotonic milliseconds

type wakeReport struct {
	execution string
	reason    hubclient.WakeReason
	until     int64
}

func (t *transaction) reportWake(e execution, r Request) {
	if e.Client != "codex" || r.Source != "shim" {
		return
	}
	switch r.Wake {
	case hubclient.WakeOff, hubclient.WakeLastTurnFailed, hubclient.WakeEarlierOpen, hubclient.WakeUnknown, hubclient.WakeWaitingForHook:
		t.wakeReport = &wakeReport{e.ID, r.Wake, t.s.clock.Tick() + wakeReportTTL}
	}
}

func (s *Store) saveWakeReport(report wakeReport) {
	tick := s.clock.Tick()
	if s.wakeReports == nil {
		s.wakeReports = make(map[string]wakeReport)
	}
	if tick >= s.wakeSweepAt {
		maps.DeleteFunc(s.wakeReports, func(_ string, r wakeReport) bool { return r.until <= tick })
		s.wakeSweepAt = tick + wakeReportTTL
	}
	s.wakeReports[report.execution] = report
}

func (t *transaction) wakeReason(execution string, hookSeen int64) hubclient.WakeReason {
	var reason hubclient.WakeReason
	if report := t.s.wakeReports[execution]; report.until > t.s.clock.Tick() {
		reason = report.reason
	}
	if hookSeen == 0 && reason == "" {
		return hubclient.WakeWaitingForHook
	}
	if hookSeen > 0 && reason == hubclient.WakeWaitingForHook {
		return hubclient.WakeUnknown
	}
	return reason
}

func (t *transaction) addPeerWake(row map[string]any, client, state, execution string, hookSeen int64) {
	if client == "codex" && state == "active" {
		if reason := t.wakeReason(execution, hookSeen); reason != "" {
			row["wake"] = string(reason)
		}
	}
}

// Doctor asks only for live sessions on its own host and platform.
func (t *transaction) addDoctorWake(r Request, out map[string]any) error {
	visible, args := t.scope.sql("e.repository_id", false)
	rows, err := t.rows(`SELECT e.id,a.name,e.hook_seen_ms FROM Execution e JOIN Agent a ON a.id=e.agent_id
 WHERE e.host_id=? AND e.client='codex' AND e.state='active' AND e.boot_epoch=? AND e.deadline_tick_ms>? AND e.recovery_deadline IS NULL
 AND (?4='' OR e.worktree='' OR (e.worktree GLOB '[A-Za-z]:*' OR replace(substr(e.worktree,1,2),'\','/')='//')=(?4='windows'))
 AND a.retired_ms IS NULL AND `+visible+` ORDER BY a.name LIMIT 100`, append([]any{r.Host, t.s.epoch, t.s.clock.Tick(), r.Platform}, args...)...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	wake := map[string]hubclient.WakeReason{}
	for rows.Next() {
		var execution, name string
		var hookSeen int64
		rows.Scan(&execution, &name, &hookSeen)
		if reason := t.wakeReason(execution, hookSeen); reason != "" {
			wake[name] = reason
		}
	}
	if len(wake) > 0 {
		out["wake"] = wake
	}
	return rows.Err()
}
