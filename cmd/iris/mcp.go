package main

import (
	"context"
	"errors"
	"flag"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/mcpserver"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/wake"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpWakeWorker interface{ Run(context.Context) }

// These boundaries let tests control stdio transport, evidence timing and the optional worker.
var mcpStdioTransport = func() mcp.Transport { return &mcp.StdioTransport{} }
var mcpObserver = hook.Observer
var mcpAncestor = binding.AncestorFor
var newBindingSessions = hook.NewSessions
var newMCPWakeWorker = func(resolver *binding.Resolver, sessions *hook.Sessions, version func() string, observe func(string)) mcpWakeWorker {
	return wake.New(resolver, sessions, version, observe)
}

const mcpUsage = "usage: iris mcp --client <client> [--hub-url url] [--token-file path] [--wake=true|false] [--mcp-wake]"

func runMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	client := fs.String("client", "", "agent client")
	wakeFlag := fs.Bool("wake", false, "wake this native session when attention is pending (default for Codex; --wake=false disables; accepted and ignored for Kimi, which a one-shot watcher wakes)")
	mcpWake := fs.Bool("mcp-wake", false, "expose the Antigravity-only read-only wait_for_attention background tool")
	hubURL := fs.String("hub-url", "", "hub base URL (overrides IRIS_HUB_URL and client.json for this MCP process)")
	tokenFile := fs.String("token-file", "", "bearer token file (overrides IRIS_TOKEN_FILE and client.json for this MCP process)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *client == "" || fs.NArg() != 0 {
		return errors.New(mcpUsage)
	}
	wakeEnabled := *client == "codex"
	badOverride := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "wake":
			wakeEnabled = *wakeFlag
		case "hub-url", "token-file":
			if strings.TrimSpace(f.Value.String()) == "" {
				badOverride = true
			}
		}
	})
	if badOverride {
		return errors.New(mcpUsage)
	}
	if wakeEnabled && *client != "codex" && *client != "kimi" {
		return errors.New("--wake requires --client codex or kimi")
	}
	if *mcpWake && hook.Canonical(*client) != hook.ClientAntigravity {
		return errors.New("--mcp-wake requires --client antigravity")
	}
	// ADR 030 retires Kimi's web worker (ADR 026): a Kimi TUI holds its session lock, so the worker
	// cannot reach it. An old --wake is still accepted, so existing arguments keep working, and it
	// starts nothing.
	if *client == "kimi" {
		wakeEnabled = false
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	parent, err := watchParent()
	if err != nil {
		return err
	}
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait(); parent.Close() }()
	config := (hubclient.EnvConfig{
		FlagHubURL:    *hubURL,
		FlagTokenFile: *tokenFile,
	}).Load()
	resolver := binding.New(&hubclient.Client{Config: config}, *client)
	resolver.Ancestor = mcpAncestor(*client)
	resolver.Getenv = mcpSessionEnv(*client, resolver.Getenv, resolver.Ancestor, config.TokenFile)
	resolver.SuccessionEnabled = config.SuccessionEnabledContext
	resolver.ParentAlive = parent.Alive
	resolver.WakeDisabled = !wakeEnabled
	// What a tool call's ids show goes to the log doctor reads, within a hook's small budget.
	// Pin the resolved token path so long-lived observations never re-read client.json.
	observeEnv := map[string]string{"IRIS_TOKEN_FILE": config.TokenFile}
	resolver.Observe = mcpObserver(func(k string) string { return observeEnv[k] }, *client)
	mismatched := resolver.CheckClient()
	sessions, tokenErr := bindingSessions(resolver, config)
	workers.Add(1)
	go func() { defer workers.Done(); resolver.Maintain(ctx, "shim", 20*time.Second, parent.Alive, cancel) }()
	var options []mcpserver.Option
	if wakeEnabled && !mismatched {
		if tokenErr != nil {
			resolver.Observe("wake_invalid_state")
		} else {
			var version atomic.Value
			version.Store("")
			options = append(options, mcpserver.WithClientVersion(func(v string) { version.Store(v) }))
			worker := newMCPWakeWorker(resolver, sessions, func() string { return version.Load().(string) }, resolver.Observe)
			workers.Add(1)
			go func() { defer workers.Done(); worker.Run(ctx) }()
		}
	}
	if *mcpWake {
		configDir := ""
		if config.TokenFile != "" {
			configDir = filepath.Dir(config.TokenFile)
		}
		options = append(options, mcpserver.WithAntigravityWait(mcpserver.AntigravityWaitConfig{
			ConfigDir: configDir,
			Ancestor:  resolver.Ancestor,
			Sessions:  sessions,
		}))
	}
	return mcpserver.New(resolver, options...).Run(ctx, mcpStdioTransport())
}

func bindingSessions(resolver *binding.Resolver, config hubclient.Resolved) (*hook.Sessions, error) {
	tokenPath, err := config.TokenPath()
	if err != nil {
		return nil, err
	}
	sessions := newBindingSessions(tokenPath)
	connectBindingSessions(resolver, sessions)
	return sessions, nil
}

func connectBindingSessions(resolver *binding.Resolver, sessions *hook.Sessions) {
	sessions.SetPublicationGuards(resolver.SuccessionObserved, resolver.ParentAlive)
	resolver.Evidence = sessions
	resolver.Recall = sessions.RecallBindingGeneration
	resolver.Peek = sessions.PeekBindingGeneration
	resolver.PeekExact = sessions.PeekExact
	resolver.ObserveBindingRefusal = sessions.ObserveBindingRefusal
}

// mcpSessionEnv gives a Grok MCP server the session id its hooks recorded. Grok Build 2.0 starts
// MCP servers without GROK_SESSION_ID (#579, #589), and the hub matches a client process alone
// only for a process known to host one session, which Grok's is not. The SessionStart hook writes
// the id beside the token, keyed by the grok process's pid and start time, as it does for
// iris watch; the server reads it when the variable is empty. The file is looked for beside the
// token this server resolved, so --token-file moves it with the token. It binds only after a hook
// ran under the same token directory: a server whose hooks did not run, or ran under another
// token, still has no session id and asks for the execution handle. One grok process is assumed
// to host one top-level session at a time; a later SessionStart replaces the file.
func mcpSessionEnv(client string, getenv func(string) string, ancestor func() (proc.Ancestor, error), tokenFile string) func(string) string {
	if hook.Canonical(client) != hook.ClientGrok {
		return getenv
	}
	beside := func(key string) string {
		if key == "IRIS_TOKEN_FILE" && tokenFile != "" {
			return tokenFile
		}
		return getenv(key)
	}
	session := hook.GrokSessionEnv(beside, ancestor)
	return func(key string) string {
		if key == "GROK_SESSION_ID" {
			return session(key)
		}
		return getenv(key)
	}
}
