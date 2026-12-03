// Part of the schemaf framework — https://github.com/flocko-motion/schemaf
// Read the docs, report bugs and feature requests as GitHub issues. We respond quickly.

package run

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	cli "github.com/flocko-motion/schemaf/cli"
)

func newPrerunCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "prerun <test|dev|app> <project-name>",
		Short: "Prepare a command that compiles the project's Go",
		Long: `Called by schemaf.sh, from the project root, before every command that
compiles the project's Go: test, dev and the app's subcommands (app).

All of them prepare the frontend first: npm ci in frontend/ when its packages
are missing or differ from the lockfile, then its build:go script, if any
(INSTALL.md › schemaf.sh, EXTEND.md › build:go). This has to happen before the
app compiles, so it can't live in the app binary.

test also checks the selected container runtime (SCHEMAF_RUNTIME) and its
compose, and refuses to start if the other runtime holds the project's
Postgres volume. ("build" and "run" do the same checks in schemaf.sh itself,
so they need no Go.)`,
		Hidden:       true,
		SilenceUsage: true, // errors here are environment problems, not usage mistakes
		Args:         cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode, project := args[0], args[1]
			switch mode {
			case "test":
				if err := cli.CheckRuntime(project, 0); err != nil {
					return err
				}
			case "dev", "app":
			default:
				return fmt.Errorf("prerun: unknown mode %q (want test, dev or app)", mode)
			}
			root, err := os.Getwd()
			if err != nil {
				return err
			}
			return cli.PrepareFrontend(root, os.Stderr)
		},
	}
}
