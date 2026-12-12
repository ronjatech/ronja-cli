package commands

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/ronjatech/ronja-cli/internal/api"
)

// A value link is a bearer credential: anyone holding it can enter the
// secret's value with no Ronja login. The command opens nothing and waits for
// nothing, since whoever it goes to may fill it days from now, and prints it
// only because it was asked for.

const valueLinkOlderServer = "this Ronja server can't prepare a link to enter a value yet (the CLI is newer); update it, or enter the value on the secret's page in Ronja"

// runSecretValueLink prepares the link on secret id and prints it.
func runSecretValueLink(ctx context.Context, client *api.Client, id string, replace bool) error {
	link, err := client.PrepareValueLink(ctx, id, replace)
	if err != nil {
		return valueLinkError(err, id)
	}
	if flagJSON {
		return emitJSON(map[string]any{"secretID": link.SecretID, "url": link.URL, "expiresAt": link.ExpiresAt})
	}
	printValueLink(link)
	return nil
}

// runSecretCreateLink makes the pending secret, then its link. A link that
// could not be prepared leaves the secret pending, and the error says so.
func runSecretCreateLink(ctx context.Context, client *api.Client, in api.CreatePendingSecretInput) error {
	started, err := client.CreatePendingSecret(ctx, in)
	if err != nil {
		return pendingCreateError(err, in.FeatureID)
	}
	sec := started.Secret
	link, err := client.PrepareValueLink(ctx, sec.ID, false)
	if err != nil {
		return fmt.Errorf("secret %s is made, with no value yet, but its link is not: %w — prepare one with `ronja secret new-value %s --link`",
			sec.ID, valueLinkError(err, sec.ID), sec.ID)
	}
	featureID := in.FeatureID
	if sec.FeatureID != nil && *sec.FeatureID != "" {
		featureID = *sec.FeatureID
	}
	if flagJSON {
		return emitJSON(map[string]any{
			"id": sec.ID, "name": sec.Name, "secretType": in.SecretType, "featureID": featureID,
			"reused": started.Reused, "url": link.URL, "expiresAt": link.ExpiresAt,
		})
	}
	if started.Reused {
		fmt.Fprintf(os.Stderr, "Using the pending secret you started earlier: %s\n", sec.ID)
	}
	fmt.Fprintf(os.Stdout, "%s  %s (%s, feature %s, no value yet)\n", sec.ID, sec.Name, in.SecretType, featureID)
	printValueLink(link)
	return nil
}

// printValueLink: the link alone on stdout, as `secret connect --link` prints
// one, so it can be captured; the rest on stderr.
func printValueLink(link *api.ValueLink) {
	fmt.Fprintf(os.Stderr, "Send this link to whoever holds the value. Anyone holding it can enter it, with no Ronja login, until %s.\n",
		link.ExpiresAt.Local().Format("2 Jan 2006 15:04"))
	fmt.Fprintln(os.Stdout, link.URL)
	fmt.Fprintf(os.Stderr, "It is shown only this once. See how it went: ronja api /api/v2/secret/%s\n", link.SecretID)
}

// valueLinkError passes the server's sentence through, which says who may
// prepare one and why not.
func valueLinkError(err error, id string) error {
	msg := api.CodeOf(err)
	switch status := api.StatusOf(err); {
	case status == http.StatusNotFound && msg == "", status == http.StatusMethodNotAllowed:
		// Not the API's {"error": …} shape: no route answered at all.
		return errors.New(valueLinkOlderServer)
	case status == http.StatusNotFound:
		return fmt.Errorf("secret %s was not found — check the ID, and that you can see it", id)
	case status == http.StatusForbidden && (api.WireCodeOf(err) == api.InsufficientScopeCode || scopeDenied(err)):
		return errors.New("this login's token cannot write secrets (needs secrets:write) — use a token that has it; `ronja login` stores one that acts with your full permissions")
	case msg != "" && (status == http.StatusConflict || status == http.StatusBadRequest || status == http.StatusForbidden):
		return errors.New(msg)
	}
	return err
}

// pipedValue reports a value that may be waiting on stdin, which a command
// that reads none refuses rather than drops: a file with content, or a pipe,
// which can't be read without waiting on whoever writes it.
func pipedValue() bool {
	if isTerminal(os.Stdin) {
		return false
	}
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	mode := info.Mode()
	return mode&os.ModeNamedPipe != 0 || (mode.IsRegular() && info.Size() > 0)
}
