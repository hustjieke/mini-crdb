package main

import (
	"fmt"
	"os"
)

var (
	// Version 与 GitCommit 由 Makefile 通过 -ldflags 注入。
	Version   = "0.1.0-dev"
	GitCommit = "none"
)

func main() {
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}
