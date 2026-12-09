package main

import (
	"os"

	"github.com/jihuanshe/linear/internal/cli"
	"github.com/jihuanshe/linear/internal/output"
)

var (
	version = "0.0.0-dev"
	commit  = ""
	builtAt = ""
)

func main() {
	code := cli.Run(
		os.Args[1:],
		cli.BuildInfo{
			Version: version,
			Commit:  commit,
			BuiltAt: builtAt,
		},
		os.Stdin,
		os.Stdout,
		os.Stderr,
		output.IsTTY(os.Stdout),
	)
	os.Exit(code)
}
