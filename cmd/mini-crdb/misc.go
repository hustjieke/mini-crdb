package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

func newSQLCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "sql",
		Short: "Open the built-in SQL shell (available in M2)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return fmt.Errorf("mini-crdb sql: SQL interface not implemented yet (M2)")
		},
	}
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("mini-crdb %s (git: %s)\n", Version, GitCommit)
		},
	}
}
