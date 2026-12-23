package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

const tokenUsage = "usage: iris token add <name> | list | revoke <name>\n" +
	"       iris token [--owner-token-file PATH] add --host-id ID NAME\n" +
	"       iris token [--owner-token-file PATH] observe (--host-id ID | --clear) NAME\n" +
	"       iris token --owner-token-file PATH (list | revoke NAME)"

var (
	errOwnerTokenFile  = errors.New("owner token file unavailable or invalid")
	readOwnerTokenFile = os.ReadFile
)

// ownerTokenFileConfig overrides the credential after the ordinary configuration
// has resolved the hub URL. It never uses the owner file to discover client.json.
type ownerTokenFileConfig struct {
	hubclient.Config
	path string
}

func (c ownerTokenFileConfig) Token() (string, error) {
	info, err := os.Lstat(c.path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errOwnerTokenFile
	}
	raw, err := readOwnerTokenFile(c.path)
	if err != nil {
		return "", errOwnerTokenFile
	}
	token := strings.TrimSpace(string(raw))
	if !usableTokenText(token) {
		return "", errOwnerTokenFile
	}
	return token, nil
}

func usableTokenText(token string) bool {
	return token != "" && utf8.ValidString(token) && strings.IndexFunc(token, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) < 0
}

func withOwnerTokenFile(client *hubclient.Client, path string) *hubclient.Client {
	if path == "" || client == nil || client.Config == nil {
		return client
	}
	ownerClient := *client
	ownerClient.Config = ownerTokenFileConfig{Config: ownerClient.Config, path: path}
	return &ownerClient
}

func runToken(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return tokenCommand(ctx, &hubclient.Client{Config: hubclient.NewConfig()}, args, os.Stdout)
}

func tokenCommand(ctx context.Context, client *hubclient.Client, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("token", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	ownerPath := flags.String("owner-token-file", "", "existing owner credential file")
	if err := flags.Parse(args); err != nil || flags.NArg() == 0 || (flags.NFlag() != 0 && *ownerPath == "") {
		return errors.New(tokenUsage)
	}
	client = withOwnerTokenFile(client, *ownerPath)
	args = flags.Args()
	switch {
	case args[0] == "add":
		return addTokenCommand(ctx, client, args[1:], stdout)
	case args[0] == "observe":
		return observeTokenCommand(ctx, client, args[1:], stdout)
	case len(args) == 1 && args[0] == "list":
		return listTokenCommand(ctx, client, stdout)
	case len(args) == 2 && args[0] == "revoke":
		if err := client.Do(ctx, "DELETE", "/v1/tokens/"+url.PathEscape(args[1]), nil, nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(stdout, "revoked", args[1])
	default:
		return errors.New(tokenUsage)
	}
	return nil
}

func listTokenCommand(ctx context.Context, client *hubclient.Client, stdout io.Writer) error {
	var out struct {
		Mode         string `json:"host_token_mode"`
		OwnerLastUse *int64 `json:"legacy_owner_last_machine_use_ms"`
		Tokens       []struct {
			Name           string `json:"name"`
			Revoked        *int64 `json:"revoked_ms"`
			HostID         string `json:"host_id"`
			LastUse        *int64 `json:"last_used_ms"`
			LastMachineUse *int64 `json:"last_machine_use_ms"`
			OwnerAccountID string `json:"owner_account_id"`
			Label          string `json:"label"`
		} `json:"tokens"`
	}
	if err := client.Do(ctx, "GET", "/v1/tokens", nil, &out); err != nil {
		return err
	}
	if out.Mode != "" {
		_, _ = fmt.Fprintf(stdout, "host_token_mode\t%q\n", out.Mode)
	}
	if out.Mode != "" || out.OwnerLastUse != nil {
		_, _ = fmt.Fprintf(stdout, "legacy_owner_last_machine_use\t%s\n", tokenUseTime(out.OwnerLastUse))
	}
	for _, token := range out.Tokens {
		state := "active"
		if token.Revoked != nil {
			state = "revoked"
		}
		_, _ = fmt.Fprintf(stdout, "%s\t%s", token.Name, state)
		if out.Mode != "" || token.HostID != "" {
			host := "unbound"
			if token.HostID != "" {
				host = strconv.QuoteToASCII(token.HostID)
			}
			_, _ = fmt.Fprintf(stdout, "\thost_id=%s", host)
		}
		if out.Mode != "" || token.LastUse != nil {
			_, _ = fmt.Fprintf(stdout, "\tlast_used=%s", tokenUseTime(token.LastUse))
		}
		if token.LastMachineUse != nil {
			_, _ = fmt.Fprintf(stdout, "\tlast_machine_use=%s", tokenUseTime(token.LastMachineUse))
		}
		if token.OwnerAccountID != "" {
			// The account's person chose the label, so it is quoted like the host ID.
			_, _ = fmt.Fprintf(stdout, "\towner=%s\tlabel=%s", token.OwnerAccountID, strconv.QuoteToASCII(token.Label))
		}
		_, _ = fmt.Fprintln(stdout)
	}
	return nil
}

func tokenUseTime(ms *int64) string {
	if ms == nil {
		return "never"
	}
	return time.UnixMilli(*ms).UTC().Format(time.RFC3339Nano)
}

func addTokenCommand(ctx context.Context, client *hubclient.Client, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("token add", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	hostID := flags.String("host-id", "", "exact logical host ID")
	if err := flags.Parse(args); err != nil || flags.NArg() != 1 || (flags.NFlag() != 0 && (*hostID == "" || !utf8.ValidString(*hostID))) {
		return errors.New(tokenUsage)
	}
	name := flags.Arg(0)
	if *hostID == "" {
		var out struct {
			Token string `json:"token"`
		}
		if err := client.Do(ctx, "POST", "/v1/tokens", map[string]string{"host": name}, &out); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(stdout, out.Token)
		return nil
	}
	if name == "" || !utf8.ValidString(name) {
		return errors.New(tokenUsage)
	}
	token, err := issueHostToken(ctx, client, name, *hostID)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, token)
	return err
}

// issueHostToken gets a new token called name that works only for hostID.
func issueHostToken(ctx context.Context, client *hubclient.Client, name, hostID string) (string, error) {
	var out struct {
		Name   string `json:"name"`
		HostID string `json:"host_id"`
		Token  string `json:"token"`
	}
	if err := client.Do(ctx, "POST", "/v1/tokens/host", map[string]string{"name": name, "host_id": hostID}, &out); err != nil {
		return "", tokenUpdateError(err)
	}
	if out.Name != name || out.HostID != hostID || !usableTokenText(out.Token) {
		return "", errors.New("hub did not confirm the requested host token")
	}
	return out.Token, nil
}

func observeTokenCommand(ctx context.Context, client *hubclient.Client, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("token observe", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	hostID := flags.String("host-id", "", "owner-verified logical host ID")
	clear := flags.Bool("clear", false, "clear the observation host")
	if err := flags.Parse(args); err != nil || flags.NArg() != 1 || flags.NFlag() != 1 ||
		flags.Arg(0) == "" || (*clear == (*hostID != "")) || !utf8.ValidString(*hostID) {
		return errors.New(tokenUsage)
	}
	if *clear {
		hostID = nil
	}
	if err := client.Do(ctx, "PUT", "/v1/tokens/"+url.PathEscape(flags.Arg(0))+"/observation-host", map[string]*string{"host_id": hostID}, nil); err != nil {
		return tokenUpdateError(err)
	}
	_, err := fmt.Fprintln(stdout, "observation host updated")
	return err
}

// A response or transport error may contain request data. These operations
// keep the fixed domain reason without printing text supplied by the hub.
func tokenUpdateError(err error) error {
	if errors.Is(err, errOwnerTokenFile) {
		return errOwnerTokenFile
	}
	var domain *hubclient.Error
	if errors.As(err, &domain) {
		switch domain.Code {
		case "bad_request", "forbidden", "unauthorized", "not_found", "conflict":
			return fmt.Errorf("hub refused the token update (%s)", domain.Code)
		}
	}
	return errors.New("host token update failed")
}
