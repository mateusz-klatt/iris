package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

const connectorUsage = "usage: iris connector [--owner-token-file PATH] client add --name NAME --redirect-uri URI [--redirect-uri URI]... [--auth-method client_secret_basic|client_secret_post]\n" +
	"       iris connector [--owner-token-file PATH] client list\n" +
	"       iris connector [--owner-token-file PATH] client remove ID"

// connectorClient is a registered remote MCP connector client as the hub lists it (ADR 045). A
// client without an owner is shared: any person may approve it (ADR 050).
type connectorClient struct {
	ID             string   `json:"client_id"`
	OwnerAccountID string   `json:"owner_account_id"`
	Name           string   `json:"name"`
	AuthMethod     string   `json:"auth_method"`
	RedirectURIs   []string `json:"redirect_uris"`
	Grants         int      `json:"grants"`
}

func runConnector(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return connectorCommand(ctx, &hubclient.Client{Config: hubclient.NewConfig()}, args, os.Stdout)
}

// connectorCommand manages connector clients. Every route is the owner's only.
func connectorCommand(ctx context.Context, client *hubclient.Client, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("connector", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	ownerPath := flags.String("owner-token-file", "", "existing owner credential file")
	if err := flags.Parse(args); err != nil || flags.NArg() < 2 || flags.Arg(0) != "client" || (flags.NFlag() != 0 && *ownerPath == "") {
		return errors.New(connectorUsage)
	}
	client = withOwnerTokenFile(client, *ownerPath)
	args = flags.Args()[1:]
	switch {
	case args[0] == "add":
		return addConnectorClient(ctx, client, args[1:], stdout)
	case len(args) == 1 && args[0] == "list":
		var out struct {
			Clients []connectorClient `json:"clients"`
		}
		if err := client.Do(ctx, "GET", "/v1/connector/clients", nil, &out); err != nil {
			return err
		}
		for _, c := range out.Clients {
			use := "shared"
			if c.OwnerAccountID != "" {
				use = "owner=" + c.OwnerAccountID
			}
			_, _ = fmt.Fprintf(stdout, "%s\t%s\t%s\tgrants=%d\t%s\t%s\n", c.ID, c.Name, c.AuthMethod, c.Grants, use, strings.Join(c.RedirectURIs, " "))
		}
		return nil
	case len(args) == 2 && args[0] == "remove":
		if err := client.Do(ctx, "DELETE", "/v1/connector/clients/"+url.PathEscape(args[1]), nil, nil); err != nil {
			return err
		}
		_, err := fmt.Fprintln(stdout, "removed", args[1], "and revoked its grants")
		return err
	}
	return errors.New(connectorUsage)
}

// redirectFlags collects a repeated --redirect-uri in the order given.
type redirectFlags []string

func (r *redirectFlags) String() string     { return strings.Join(*r, " ") }
func (r *redirectFlags) Set(v string) error { *r = append(*r, v); return nil }

// addConnectorClient prints the new client's secret once. The hub keeps only its hash, so a
// lost secret means removing the client and adding it again.
func addConnectorClient(ctx context.Context, client *hubclient.Client, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("connector client add", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	name := flags.String("name", "", "the client's name, shown on the consent page")
	method := flags.String("auth-method", "client_secret_basic", "client_secret_basic or client_secret_post")
	var redirects redirectFlags
	flags.Var(&redirects, "redirect-uri", "an exact https callback the assistant shows; repeat for more")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || *name == "" || len(redirects) == 0 {
		return errors.New(connectorUsage)
	}
	var out struct {
		Client connectorClient `json:"client"`
		Secret string          `json:"client_secret"`
	}
	body := map[string]any{"name": *name, "redirect_uris": []string(redirects), "auth_method": *method}
	if err := client.Do(ctx, "POST", "/v1/connector/clients", body, &out); err != nil {
		return err
	}
	if out.Client.ID == "" || !usableTokenText(out.Secret) {
		return errors.New("hub did not confirm the new connector client")
	}
	_, err := fmt.Fprintf(stdout, "client_id\t%s\nclient_secret\t%s\nThe secret is shown only this once. Paste both into the assistant's OAuth settings.\n", out.Client.ID, out.Secret)
	return err
}
