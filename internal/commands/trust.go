package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/config"
	"github.com/spf13/cobra"
)

// maxTrustFor is the server's bound on a trusted sign-in (cli_auth_requests'
// CHECK); checked here too so a typo fails before a browser opens.
const maxTrustFor = 8 * time.Hour

func newTrustCmd() *cobra.Command {
	var trustFor time.Duration
	var noBrowser bool

	cmd := &cobra.Command{
		Use:   "trust",
		Short: "Get a short-lived trusted token for actions that otherwise need you in the browser",
		Long: `Get a short-lived trusted token for actions that otherwise need you in the browser.

Some actions are refused to every token and answer "this action can only be
taken by a person signed in to Ronja". For an Admin or Super Admin, a trusted
token may take these ones: inviting, resending and removing members, giving and
taking roles, putting people in access groups and Spaces, giving groups
features, people properties, guest groups and app rules. Every other such action
still needs you in the browser, and every role rule still applies.

ronja trust signs in a second personal token beside the profile's usual one,
like ronja login: it prints a link, you approve it in the browser, signed in as
yourself (only you can approve it), and the CLI stores the token. Every command
on this profile uses it until it expires, then the usual token again.

--for is how long it lives and is trusted: 1h unless you say, at most 8h.

  ronja trust --for 2h
  ronja trust end        revoke it now and go back to the usual token`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if trustFor < time.Minute || trustFor > maxTrustFor {
				return fmt.Errorf("--for must be from 1m to 8h, got %s", trustFor)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()
			return startTrust(ctx, trustFor, noBrowser)
		},
	}
	durationFlag(cmd, &trustFor, "for", time.Hour, "how long the trusted token lives, at most 8h")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "print the URL instead of opening a browser")
	cmd.AddCommand(newTrustEndCmd())
	return cmd
}

// trustProfile is the stored profile a trusted token goes beside. An
// environment token would win over it on every command, so it is refused.
func trustProfile() (*config.Resolved, error) {
	resolved, err := config.Resolve(flagURL, flagProfile)
	if err != nil {
		return nil, err
	}
	if resolved.FromEnv {
		return nil, fmt.Errorf("$%s is set and wins over every token stored in a profile, so ronja trust and ronja trust end act only with it unset — unset it (sign in with `ronja login` if you have no profile) and run the command again", config.EnvToken)
	}
	if resolved.Profile == "" || resolved.Entry == nil || resolved.Entry.Token == "" {
		return nil, notSignedIn(resolved)
	}
	return resolved, nil
}

func startTrust(ctx context.Context, trustFor time.Duration, noBrowser bool) error {
	resolved, err := trustProfile()
	if err != nil {
		return err
	}
	profile := resolved.Profile
	client := api.New(resolved.URL, resolved.Entry.Token)
	start, err := client.StartTrustedDevice(ctx, clientName(), trustFor.String())
	if err != nil {
		return fmt.Errorf("start a trusted sign-in on profile %q: %w", profile, err)
	}

	out := os.Stderr
	fmt.Fprintf(out, "\n  Your code: %s\n", start.UserCode)
	fmt.Fprintf(out, "  Approve it yourself, signed in to Ronja: the token is trusted for %s.\n\n", trustFor)
	spawned := false
	if !noBrowser {
		spawned = openBrowser(start.VerificationURIComplete) == nil
	}
	if spawned {
		fmt.Fprintf(out, "  Opening %s in your browser.\n", start.VerificationURI)
		fmt.Fprintf(out, "  If nothing opened, approve here instead (expires in %s):\n  %s\n\n", expiresIn(start), start.VerificationURIComplete)
	} else {
		fmt.Fprintf(out, "  Open to approve (expires in %s):\n  %s\n\n", expiresIn(start), start.VerificationURIComplete)
	}
	fmt.Fprintf(out, "  Waiting for approval... (Ctrl-C to cancel)\n")

	token, err := client.PollDevice(ctx, start)
	if err != nil {
		switch {
		case errors.Is(err, api.ErrDeviceDenied):
			return errors.New("the trusted sign-in was declined in the browser")
		case errors.Is(err, api.ErrDeviceExpired):
			return errors.New("the code expired — run ronja trust again")
		case errors.Is(err, context.Canceled):
			return errors.New("trusted sign-in cancelled")
		}
		return err
	}

	if err := notTrustedRefusal(token.ExpiresAt, trustFor, time.Now()); err != nil {
		// With the token it was handed: a server that ignored trustedFor let
		// anyone approve, so the token may be another person's.
		if rerr := api.New(resolved.URL, token.Token).RevokeMyToken(ctx, token.TokenID); rerr != nil && api.StatusOf(rerr) != 404 {
			return fmt.Errorf("%w; revoking the token it handed over (%s) failed too: %v, so delete it under Account -> Access tokens", err, token.TokenID, rerr)
		}
		return fmt.Errorf("%w; the token it handed over was revoked and nothing was stored", err)
	}

	// Stored before anything else: the server hands the value over once.
	var previous *config.TrustedToken
	err = config.Update(func(f *config.File) error {
		p, ok := f.Profiles[profile]
		if !ok || p == nil {
			return fmt.Errorf("profile %q disappeared while waiting for approval", profile)
		}
		if token.TenantID != "" && p.TenantID != "" && token.TenantID != p.TenantID {
			return fmt.Errorf("the trusted token is for organization %s, but profile %q is for %s", token.TenantID, profile, p.TenantID)
		}
		previous = p.Trusted
		p.Trusted = &config.TrustedToken{Token: token.Token, TokenID: token.TokenID, ExpiresAt: token.ExpiresAt}
		return nil
	})
	if err != nil {
		return fmt.Errorf("store the trusted token that was just issued: %w", err)
	}
	// One trusted token per profile: the one it replaces is revoked, not left
	// alive on the server.
	if previous != nil && previous.TokenID != "" && previous.TokenID != token.TokenID {
		if err := client.RevokeMyToken(ctx, previous.TokenID); err != nil && api.StatusOf(err) != 404 {
			fmt.Fprintf(out, "  Warning: the trusted token this one replaces (%s) could not be revoked: %v\n", previous.TokenID, err)
		}
	}

	if flagJSON {
		return emitJSON(map[string]any{
			"url":          resolved.URL,
			"profile":      profile,
			"trusted":      true,
			"tokenID":      token.TokenID,
			"trustedUntil": token.ExpiresAt,
		})
	}
	fmt.Fprintf(out, "\n  Trusted %s. Commands on profile %q use the trusted token until then.\n", describeTrustedUntil(token.ExpiresAt), profile)
	fmt.Fprintf(out, "  End it sooner with `ronja trust end`.\n\n")
	return nil
}

// trustSkew is how much later than --for a trusted token may expire: the
// server starts its clock when the token is collected, after the approval.
const trustSkew = 5 * time.Minute

// notTrustedRefusal refuses a token that expires later than now + trustFor +
// trustSkew, or whose expiry does not parse: the server made an ordinary
// sign-in of it, as one older than `ronja trust` does with the trustedFor it
// does not know, and storing it as trusted would use a 90-day token for every
// command while saying it ends within the hour.
func notTrustedRefusal(expiresAt string, trustFor time.Duration, now time.Time) error {
	at, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil || at.After(now.Add(trustFor+trustSkew)) {
		return fmt.Errorf("the server did not make this token trusted: it expires at %q, not within --for %s, so the server is probably older than this CLI and does not know ronja trust", expiresAt, trustFor)
	}
	return nil
}

func expiresIn(start *api.DeviceStart) string {
	return (time.Duration(start.ExpiresIn) * time.Second).Round(time.Minute).String()
}

func newTrustEndCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "end",
		Short: "Revoke the trusted token and go back to the usual one",
		Long: `Revoke the profile's trusted token on the server and forget it here. Commands
use the profile's usual token again.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolved, err := trustProfile()
			if err != nil {
				return err
			}
			trusted := resolved.Entry.Trusted
			if trusted == nil {
				if flagJSON {
					return emitJSON(map[string]any{"profile": resolved.Profile, "ended": false})
				}
				fmt.Fprintf(os.Stderr, "  Profile %q has no trusted token.\n", resolved.Profile)
				return nil
			}
			// With the usual token: the trusted one may already have expired.
			client := api.New(resolved.URL, resolved.Entry.Token)
			if err := client.RevokeMyToken(cmd.Context(), trusted.TokenID); err != nil && api.StatusOf(err) != 404 {
				return fmt.Errorf("revoke the trusted token %s: %w (it is still stored; run ronja trust end again)", trusted.TokenID, err)
			}
			if err := config.Update(func(f *config.File) error {
				if p := f.Profiles[resolved.Profile]; p != nil && p.Trusted != nil && p.Trusted.TokenID == trusted.TokenID {
					p.Trusted = nil
				}
				return nil
			}); err != nil {
				return err
			}
			if flagJSON {
				return emitJSON(map[string]any{"profile": resolved.Profile, "ended": true, "tokenID": trusted.TokenID})
			}
			fmt.Fprintf(os.Stderr, "  Trusted token revoked. Profile %q uses its usual token again.\n", resolved.Profile)
			return nil
		},
	}
}
