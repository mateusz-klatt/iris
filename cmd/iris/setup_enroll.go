package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// iris setup --enroll adds this computer to a hub with a code from the console (ADR 051). A person makes
// the code there. The hub answers it once with the computer's host ID and its token.

// printEnrollPlan says what the code will change here. The clients use the hub at oldHub and the host ID
// current now.
func printEnrollPlan(out io.Writer, tokenFile, current, oldHub, newHub string) {
	_, _ = fmt.Fprintf(out, "This computer's token: %s (from the hub, for a code, with a new host ID)\n", tokenFile)
	if tokenMissing(tokenFile) {
		return
	}
	_, _ = fmt.Fprintf(out, "It replaces the token that is there now. The new host ID replaces %s.\n%s\n%s\n",
		first(current, "the one in use"), newHostIDStarts, oldHostIDEnds)
	if !sameHub(oldHub, newHub) {
		_, _ = fmt.Fprintf(out, "Stop every running client before you go on, because this hub replaces %s. Until it restarts, a running iris mcp or iris watch sends the new token to that address.\n",
			hubclient.RedactURL(oldHub))
	}
}

// askForCode reads the code from standard input, never from an argument, which other users of the
// computer can see and a shell keeps. The code works once, so it is asked for only when the token
// that it brings can be saved. The person repeats the command again after a failure.
func askForCode(out io.Writer, reader *bufio.Reader, tokenFile, again string) (string, error) {
	if err := checkTokenFile(tokenFile, again); err != nil {
		return "", err
	}
	_, _ = fmt.Fprint(out, "Code from your Account page in the hub's console: ")
	line, _ := reader.ReadString('\n')
	code := strings.TrimSpace(line)
	if code == "" {
		return "", errors.New("no code, so nothing changed")
	}
	return code, nil
}

// checkTokenFile reports why the token that the hub is about to give could not be saved in path. Setup
// asks before it changes anything. The person repeats the command again afterwards.
func checkTokenFile(path, again string) error {
	if err := config.CheckTokenFile(path); err != nil {
		return fmt.Errorf("the token cannot be saved in %s: %w\nNothing changed. Run %s again when a file can be saved there", path, err, again)
	}
	return nil
}

// enrollCommand is the command to repeat after a failure. It names the hub, because client.json can
// name another one, which must not get the code.
func enrollCommand(hubURL string) string {
	return "iris setup --hub " + hubclient.RedactURL(hubURL) + " --enroll"
}

// codeTarget is the hub that gets the code. This computer has no token for it yet, and a token that it
// has for another hub must not go there.
type codeTarget string

func (hub codeTarget) HubURL() string { return string(hub) }

func (codeTarget) Token() (string, error) { return "", nil }

// enrollComputer sends the code and saves what the hub answers.
func enrollComputer(out io.Writer, code, configFile string, update hubclient.FileConfig, configured string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var answer struct {
		HostID string `json:"host_id"`
		Token  string `json:"token"`
	}
	client := &hubclient.Client{Config: codeTarget(update.Hub)}
	again := enrollCommand(update.Hub)
	if err := client.Do(ctx, "POST", "/v1/enroll", map[string]string{"code": code}, &answer); err != nil {
		return enrollError(err, again)
	}
	if !config.ValidHostID(answer.HostID) || !usableTokenText(answer.Token) {
		return errors.New("the hub did not answer with a host ID and a token, so nothing changed here\n" + afterALostAnswer(again))
	}
	update.HostID = answer.HostID
	// The settings go first, under the configuration lock together with the token write so two
	// concurrent enrollments cannot leave the host ID of one with the token of the other (#864,
	// point 21). The other way round, a client that starts in between would send the new token to
	// the hub that the old settings name. One that runs already does so until it restarts, because
	// it keeps the address and reads the token each time. So the plan asks to stop them.
	err := hubclient.UpdateConfigAnd(configFile, update, func() error {
		return config.SaveToken(update.TokenFile, answer.Token)
	})
	if err != nil {
		return fmt.Errorf("the hub added this computer, but its token could not be saved: %w\nRemove the computer on your Account page, and run %s with a new code", err, again)
	}
	_, _ = fmt.Fprintf(out, "The hub added this computer. Its host ID is %s.\n", answer.HostID)
	printReplacedHostID(out, configured, answer.HostID)
	return nil
}

// afterALostAnswer says what to do when the hub may have used the code. It has then added a computer
// whose token nobody has, and which counts against the person's limit until they remove it.
func afterALostAnswer(again string) string {
	return "If your Account page lists this computer, remove it there. Then run " + again + " with a new code"
}

// enrollError says what the person can do next. It prints nothing that the hub wrote, because an answer
// can repeat the code.
func enrollError(err error, again string) error {
	var refusal *hubclient.Error
	if !errors.As(err, &refusal) {
		return fmt.Errorf("the hub gave no usable answer: %s\n%s", terminal(err.Error()), afterALostAnswer(again))
	}
	switch {
	case refusal.Reason() == hubclient.EnrollmentCodeReason:
		return errors.New("the hub does not accept this code. A code works once and for five minutes: make a new one on your Account page.\nIf setup sent this code before and failed, that page can list a computer that nobody uses: remove it there")
	case refusal.Code == "unauthorized" || refusal.Code == "not_found":
		return errors.New("this hub adds no computers with a code at this address. Its owner turns that on with iris serve --host-self-register, which older versions of Iris don't have")
	case refusal.Code == "rate_limited":
		return fmt.Errorf("the hub gets too many codes at the moment. Run %s again in a minute, with the same code", again)
	}
	return errors.New("the hub refused the request, so nothing changed")
}
