// Command ronja-outpost is the outpost program a company's IT installs on a
// machine inside its network. It is a binary of its own, apart from ronja,
// because the installed service must change rarely while the CLI ships often.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"github.com/ronjatech/ronja-cli/internal/outpost"
	"github.com/spf13/cobra"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	root := &cobra.Command{
		Use:           "ronja-outpost",
		Short:         "Links this machine to Ronja as an outpost, as a service",
		Version:       outpost.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetArgs(args)
	exit := 0

	var opts outpost.InstallOptions
	var noSelfUpdate bool
	install := &cobra.Command{
		Use:   "install --code <code> (--allow <range>:<ports>[/udp] ... | --allow-all) [--dns <suffix>]",
		Short: "Link this machine with a code from Ronja and run the outpost as a service",
		Long: `Links this machine with the one-time code an Admin got in Ronja, makes the
outpost's keys on this machine, and installs and starts the service.

The list of what the outpost may reach is required: --allow once per range
(10.20.0.0/24:1433,445, 10.20.0.14:161/udp, or 10.20.0.0/24 for every TCP
port), or --allow-all for every private address, leaving the choice to the
list in Ronja. Run install again, without --code, to replace the list; the
key stays. Without --code or a list it keeps the list too, for changing only
--no-self-update. With a new code, the outpost links again with new keys.

The outpost updates itself to the releases Ronja names, signed with Ronja's
release key, and returns to the old one if a new one does not report within
2 minutes. --no-self-update turns that off (ronja-outpost update then updates
it); --no-self-update=false turns it on again. Without the flag, install keeps
what the last install chose.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("no-self-update") {
				opts.NoSelfUpdate = &noSelfUpdate
			}
			return outpost.Install(cmd.Context(), cmd.OutOrStdout(), opts)
		},
	}
	install.Flags().StringVar(&opts.Code, "code", "", "the link code from Ronja")
	install.Flags().StringArrayVar(&opts.Allow, "allow", nil, "a private range the outpost may reach, with ports and protocol: <range>[:<ports>][/udp]")
	install.Flags().BoolVar(&opts.AllowAll, "allow-all", false, "allow every private address, leaving the choice to the list in Ronja")
	install.Flags().StringArrayVar(&opts.DNS, "dns", nil, "a DNS suffix the outpost answers names under, such as factory.local")
	install.Flags().StringVar(&opts.URL, "url", "", "the Ronja server (default "+outpost.DefaultURL+")")
	install.Flags().StringVar(&opts.CAFile, "ca-file", "", "a PEM file of certificates to trust beside the system's, for a proxy that inspects TLS")
	install.Flags().BoolVar(&noSelfUpdate, "no-self-update", false, "take no release Ronja names; update only with ronja-outpost update")

	root.AddCommand(install,
		&cobra.Command{
			Use:   "uninstall",
			Short: "Remove the service, its keys and its config from this machine",
			Args:  cobra.NoArgs,
			RunE:  func(cmd *cobra.Command, _ []string) error { return outpost.Uninstall(cmd.OutOrStdout()) },
		},
		&cobra.Command{
			Use:   "status",
			Short: "Print the service's state, the last report's answer, the list and each check",
			Args:  cobra.NoArgs,
			RunE:  func(cmd *cobra.Command, _ []string) error { return outpost.Status(cmd.OutOrStdout()) },
		},
		&cobra.Command{
			Use:   "update",
			Short: "Update the service to the newest release, signed with Ronja's release key, kept only if it reports within 2 minutes",
			Args:  cobra.NoArgs,
			RunE:  func(cmd *cobra.Command, _ []string) error { return outpost.Update(cmd.Context(), cmd.OutOrStdout()) },
		})

	var worker bool
	runCmd := &cobra.Command{
		Use:   "run",
		Short: "The service's entry; the service manager runs it",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if worker {
				exit = outpost.RunWorker()
			} else {
				exit = outpost.RunService()
			}
			return nil
		},
	}
	runCmd.Flags().BoolVar(&worker, "worker", false, "run the worker the service supervises")
	_ = runCmd.Flags().MarkHidden("worker")
	root.AddCommand(runCmd)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "ronja-outpost:", err)
		return 1
	}
	return exit
}
