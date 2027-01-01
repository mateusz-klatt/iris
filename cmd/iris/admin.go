package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/backup"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/restorecheck"
	"github.com/mateusz-klatt/iris/internal/store"
)

const adminUsage = "usage: iris admin [--owner-token-file PATH] forget (--repository <id> | --agent <name>) [--dry-run]\n       iris admin [--owner-token-file PATH] merge [--outside] --from <id> --into <id> [--dry-run]\n       iris admin [--owner-token-file PATH] unalias --repository <id> [--dry-run] (<alias>... | - < alias-file)\n       iris admin [--owner-token-file PATH] contact --repository <id> (<agent> | --clear)\n       iris admin [--owner-token-file PATH] policy --repository <id> --claim-auto-scope repository|worktree\n       iris admin backup <hub database> <new backup file>\n       iris admin restore-check [--require-host-tokens] [--host-token-marker path] <backup file> <empty scratch directory>\n       iris admin mark-restored [--require-host-tokens] <restored hub database>\n       iris admin [--owner-token-file PATH] console (create | reset | activate) <username> < password-file\n" +
	"       iris admin [--owner-token-file PATH] notes status\n" +
	"       iris admin [--owner-token-file PATH] notes confirm-day --stream S --previous-day YYYY-MM-DD --day YYYY-MM-DD\n" +
	"       iris admin notes reconcile <stopped hub database> --no-final --days N --versions M [--apply --reviewed R]\n" +
	"       iris admin notes reopen <stopped hub database> (--all | --repository ID | --account ID) [--discard] [--access-reviewed --reviewed R]"

// adminStdin is what "iris admin unalias --repository <id> -" reads its aliases from.
var adminStdin io.Reader = os.Stdin

func runAdmin(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return adminCommand(ctx, &hubclient.Client{Config: hubclient.NewConfig()}, args, os.Stdout)
}

// adminCommand runs operator commands, which need the hub's own token. Most
// commands print the hub's answer as JSON. forget prints what it removed, or with --dry-run what it
// would remove. contact sets or clears who a repository's repo: mail reaches (ADR 004).
// --owner-token-file, before the subcommand, names that token where the client's own is
// bound to its host. The client's configuration still names the hub (ADR 040).
func adminCommand(ctx context.Context, client *hubclient.Client, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("admin", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	ownerPath := flags.String("owner-token-file", "", "existing owner credential file")
	if err := flags.Parse(args); err != nil || flags.NArg() == 0 || (flags.NFlag() != 0 && *ownerPath == "") {
		return errors.New(adminUsage)
	}
	args = flags.Args()
	// The local commands take their authority from the files they open and call no hub. They refuse
	// an owner file rather than ignore it.
	if *ownerPath != "" && (slices.Contains([]string{"backup", "restore-check", "mark-restored"}, args[0]) ||
		(args[0] == "notes" && len(args) > 1 && slices.Contains([]string{"reconcile", "reopen"}, args[1]))) {
		return errors.New(adminUsage)
	}
	client = withOwnerTokenFile(client, *ownerPath)
	var route string
	var body map[string]any
	switch args[0] {
	case "console":
		return adminConsoleCommand(ctx, client, args[1:], os.Stdin, stdout)
	case "notes":
		return adminNotesCommand(ctx, client, args[1:], stdout)
	case "merge":
		fs := flag.NewFlagSet("admin merge", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		from := fs.String("from", "", "source repository id")
		into := fs.String("into", "", "destination repository id")
		dryRun := fs.Bool("dry-run", false, "report what would move and change nothing")
		// --outside moves a folder project into its host's context of sessions outside git, on a
		// route of its own that an older hub refuses instead of running an ordinary merge (ADR 034).
		outside := fs.Bool("outside", false, "move a folder project into its host's context of sessions outside git")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *from == "" || *into == "" || *from == *into {
			return errors.New(adminUsage)
		}
		route, body = "/v1/admin/merge", map[string]any{"from_repository_id": *from, "into_repository_id": *into, "dry_run": *dryRun}
		if *outside {
			route = "/v1/admin/merge/outside"
		}
	case "unalias":
		// The owner's repair for aliases a repository learned from another checkout (ADR 032).
		// A lone "-" reads the aliases from standard input, one a line: a checkout alias holds
		// quotes that a shell would otherwise have to carry.
		fs := flag.NewFlagSet("admin unalias", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		repository := fs.String("repository", "", "repository id")
		dryRun := fs.Bool("dry-run", false, "report what would be removed and change nothing")
		if err := fs.Parse(args[1:]); err != nil || *repository == "" || fs.NArg() == 0 {
			return errors.New(adminUsage)
		}
		aliases := fs.Args()
		if len(aliases) == 1 && aliases[0] == "-" {
			raw, err := io.ReadAll(adminStdin)
			if err != nil {
				return err
			}
			aliases = nil
			for _, line := range strings.Split(string(raw), "\n") {
				if line = strings.TrimSpace(line); line != "" {
					aliases = append(aliases, line)
				}
			}
			if len(aliases) == 0 {
				return errors.New(adminUsage)
			}
		}
		route, body = "/v1/admin/unalias", map[string]any{"repository_id": *repository, "aliases": aliases, "dry_run": *dryRun}
	case "backup":
		// Local too: it reads the database file the hub serves, on the hub's machine, while
		// the hub runs.
		if len(args) != 3 {
			return errors.New(adminUsage)
		}
		return backup.Run(ctx, args[1], args[2], stdout)
	case "restore-check":
		// Local: it runs a throwaway hub on a copy of a backup and never calls the live hub
		// (ADR 006). The flags name the destination's host-token policy (ADR 040).
		fs := flag.NewFlagSet("admin restore-check", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		var opts restorecheck.Options
		fs.BoolVar(&opts.RequireHostTokens, "require-host-tokens", false, "the destination requires host-bound credentials")
		fs.StringVar(&opts.HostTokenMarker, "host-token-marker", "", "the destination's host token enforcement marker")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 2 {
			return errors.New(adminUsage)
		}
		return restorecheck.Run(ctx, fs.Arg(0), fs.Arg(1), opts, stdout)
	case "mark-restored":
		// Local and offline: it sets the restore marker in a database that no hub has open, so
		// that the next start on it runs on a new stream, as a backup's copy does (ADR 006).
		fs := flag.NewFlagSet("admin mark-restored", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		requireHostTokens := fs.Bool("require-host-tokens", false, "revoke copied named tokens and require host-bound credentials")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 1 {
			return errors.New(adminUsage)
		}
		path := fs.Arg(0)
		mark := store.MarkRestored
		report := "the next hub start on it runs on a new stream (ADR 006)"
		if *requireHostTokens {
			mark = store.MarkRestoredWithHostTokens
			report = "copied named tokens revoked and host-bound tokens required (ADR 040). The next hub start runs on a new stream (ADR 006)"
		}
		if err := mark(ctx, path, time.Now()); err != nil {
			return err
		}
		_, err := fmt.Fprintf(stdout, "restore marker set in %s: %s\n", path, report)
		return err
	case "forget":
		fs := flag.NewFlagSet("admin forget", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		repository := fs.String("repository", "", "repository id")
		agent := fs.String("agent", "", "agent name")
		dryRun := fs.Bool("dry-run", false, "report what would be removed and change nothing")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || (*repository == "") == (*agent == "") {
			return errors.New(adminUsage)
		}
		route, body = "/v1/admin/forget", map[string]any{"repository_id": *repository, "agent": *agent, "dry_run": *dryRun}
	case "contact":
		fs := flag.NewFlagSet("admin contact", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		repository := fs.String("repository", "", "repository id")
		clearContact := fs.Bool("clear", false, "remove the contact, so repo: mail reaches the human inbox")
		if err := fs.Parse(args[1:]); err != nil || *repository == "" || (fs.NArg() == 1) == *clearContact || fs.NArg() > 1 {
			return errors.New(adminUsage)
		}
		route, body = "/v1/admin/contact", map[string]any{"repository_id": *repository, "agent": fs.Arg(0)}
	case "policy":
		// The owner's claim.auto_scope. No hook payload or committed file sets it (ADR 037).
		fs := flag.NewFlagSet("admin policy", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		repository := fs.String("repository", "", "repository id")
		scope := fs.String("claim-auto-scope", "", "automatic claim scope: repository or worktree")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *repository == "" || (*scope != "repository" && *scope != "worktree") {
			return errors.New(adminUsage)
		}
		route, body = "/v1/admin/policy", map[string]any{"repository_id": *repository, "claim_auto_scope": *scope}
	default:
		return errors.New(adminUsage)
	}
	var out map[string]any
	if err := client.Do(ctx, "POST", route, body, &out); err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
