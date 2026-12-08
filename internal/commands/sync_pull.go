package commands

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ronjatech/ronja-cli/internal/wfdir"
	"github.com/spf13/cobra"
)

// newSyncPullCmd is `ronja sync pull [dir]`: the kind's own pull, for the
// one folder holding dir, whatever its kind. It is the pull of an Agent
// folder, which has no verb of its own.
func newSyncPullCmd() *cobra.Command {
	var opts pullOptions
	cmd := &cobra.Command{
		Use:   "pull [dir]",
		Short: "Take what is live into one repository folder, whatever its kind",
		Long: `Take what is live into ONE repository folder, then review the diff and commit
it; the next apply then writes nothing.

Unlike the other sync verbs it does not walk a tree: it acts on the single
folder holding [dir] (default: the working directory), found by walking up to
the nearest ronja.json, and runs that folder's own pull — ` + "`ronja workflow pull`" + `,
` + "`ronja automation pull`" + ` and so on, and for an Agent folder the only one there is.

  ronja sync pull                 rewrite the folder and record what is live
  ronja sync pull --dry-run       print the diff and write nothing

Refused when the folder has no folder id, when its stack's records in Ronja are
not usable, when it has uncommitted changes or is not in git, and when it would
overwrite or delete a file git does not track. --force overwrites them.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := flagSyncDir
			if len(args) == 1 {
				dir = args[0]
			}
			root, kind, err := syncPullFolder(dir)
			if err != nil {
				return err
			}
			report, err := runPull(cmd.Context(), kind, root, opts)
			if report != nil {
				if flagJSON {
					if emitErr := emitJSON(report); emitErr != nil {
						return emitErr
					}
				} else {
					printPullReport(kind, report)
				}
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false,
		"print the diff and write nothing, locally or on the server")
	cmd.Flags().BoolVar(&opts.Force, "force", false,
		"pull even though the folder has uncommitted changes, is not in git, or holds files git does not track that the pull overwrites — overwriting them")
	return cmd
}

// syncPullFolder is the folder holding dir and its kind, from its ronja.json.
func syncPullFolder(dir string) (string, wfdir.Kind, error) {
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", wfdir.Kind{}, fmt.Errorf("resolve %s: %w", dir, err)
	}
	if _, err := os.Stat(abs); err != nil {
		return "", wfdir.Kind{}, fmt.Errorf("%s: %w", dir, err)
	}
	root, err := wfdir.FindRoot(abs)
	if err != nil {
		if errors.Is(err, wfdir.ErrNoManifest) {
			return "", wfdir.Kind{}, fmt.Errorf("no %s in %s or any parent directory — pull runs in a folder this repository deploys", wfdir.ManifestName, abs)
		}
		return "", wfdir.Kind{}, err
	}
	kind, known, err := folderKindAt(root)
	if err != nil {
		return "", wfdir.Kind{}, err
	}
	if !known {
		return "", wfdir.Kind{}, fmt.Errorf("%s does not declare a kind this build understands — pull takes %s folders", wfdir.ManifestPath(root), folderKindLabels())
	}
	return root, kind, nil
}
