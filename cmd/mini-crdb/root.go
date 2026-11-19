package main

import "github.com/spf13/cobra"

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "mini-crdb",
		Short:         "mini-crdb: a standalone mini CockroachDB (learning project)",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newStartCmd(), newSQLCmd(), newVersionCmd())
	return root
}
