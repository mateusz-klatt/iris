package main

import (
	"fmt"
	"path/filepath"
)

// guardCI checks when ci.yml runs and what may cancel a run, then every mutation.
func guardCI(root string) ([]string, error) {
	ci, err := load(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		return nil, err
	}
	mutations := ciMutations()
	if err := verify("ci.yml", ci, checkCI, mutations); err != nil {
		return nil, err
	}
	return []string{fmt.Sprintf("ci.yml: real workflow passed; all %d mutations rejected", len(mutations))}, nil
}

// checkCI is the CI workflow's guard: a newer commit in a pull request cancels the run of the one
// before it, and no concurrency group in ci.yml cancels or drops a run on main, whose exact commit
// a release needs green. GitHub also drops a waiting run from a shared group, so each run on main
// needs its own. The check cannot stop a person from cancelling a run, or a pull request, which
// runs its own copy of ci.yml, from naming the group of a run on main.
func checkCI(ci any) error {
	g := &guard{}
	g.need(equal(at(ci, "on"), map[string]any{"push": map[string]any{"branches": []any{"main"}}, "pull_request": nil}), "ci must run on pushes to main and on every pull request, and on nothing else")
	g.need(equal(at(ci, "concurrency"), map[string]any{
		"group":              "ci-" + expression("github.event_name == 'pull_request' && github.event.pull_request.number || github.run_id"),
		"cancel-in-progress": expression("github.event_name == 'pull_request'"),
	}), "only a pull request's runs may share a group and cancel each other")
	g.need(!anyKey(at(ci, "jobs"), func(k string) bool { return k == "concurrency" }), "no job may have a concurrency group of its own")
	for _, job := range keys(at(ci, "jobs")) {
		_, called := fields(at(ci, "jobs", job))["uses"]
		g.need(!called, "job %s must not call a reusable workflow: its concurrency is not checked here", job)
	}
	return g.err
}

// ciMutations are the weakenings of ci.yml the guard must reject.
func ciMutations() []mutation {
	m := []mutation{
		{[]any{"on", "push"}, map[string]any{}},
		{[]any{"on", "push", "branches"}, []any{"main", "release/*"}},
		{[]any{"on", "pull_request"}, map[string]any{"types": []any{"opened"}}},
		{[]any{"on", "merge_group"}, map[string]any{"types": []any{"checks_requested"}}},
		{[]any{"concurrency"}, nil},
		{[]any{"concurrency"}, "ci-" + expression("github.ref")},
		{[]any{"concurrency", "cancel-in-progress"}, true},
		{[]any{"concurrency", "cancel-in-progress"}, false},
		{[]any{"concurrency", "queue"}, "max"},
		{[]any{"jobs", "test", "concurrency"}, "ci-test"},
		{[]any{"jobs", "web", "uses"}, "./.github/workflows/web.yml"},
	}
	for _, group := range []string{
		// Runs on main would share a group.
		"ci",
		expression("github.workflow") + "-" + expression("github.ref"),
		"ci-" + expression("github.event.pull_request.number"),
		// Two forks can use the same branch name.
		"ci-" + expression("github.head_ref || github.run_id"),
		// The event must decide, as it does for cancel-in-progress.
		"ci-" + expression("github.event.pull_request.number || github.run_id"),
	} {
		m = append(m, mutation{[]any{"concurrency", "group"}, group})
	}
	return m
}
