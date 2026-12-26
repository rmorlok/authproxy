package main

import (
	"errors"
	"os"
	"os/exec"

	"github.com/rmorlok/authproxy/internal/util"
	"github.com/spf13/cobra"
)

func main() {
	// Optionally load environment variables from .env files walking up
	// from the current working directory.
	util.LoadDotEnv()

	var rootCmd = &cobra.Command{
		Use: "ap",
	}

	rootCmd.AddCommand(cmdList())
	rootCmd.AddCommand(cmdGet())
	rootCmd.AddCommand(cmdDelete())
	rootCmd.AddCommand(cmdInvoke())
	rootCmd.AddCommand(cmdToolSets())
	rootCmd.AddCommand(cmdApply())
	rootCmd.AddCommand(cmdResourceEvents())
	rootCmd.AddCommand(cmdSignJwt())
	rootCmd.AddCommand(cmdVerifyJwt())
	rootCmd.AddCommand(cmdSigningProxy())
	proxyCmd := cmdProxy()
	rootCmd.AddCommand(proxyCmd)
	rootCmd.AddCommand(cmdSignMarketplaceLoginUrl())
	rootCmd.AddCommand(cmdMarketplaceLoginRedirect())

	if command, err := rootCmd.ExecuteC(); err != nil {
		// One-shot proxy invocations preserve curl/wget's exit code after
		// the shared package has shut down the ephemeral listener.
		var childExit *exec.ExitError
		if command == proxyCmd && errors.As(err, &childExit) {
			os.Exit(childExit.ExitCode())
		}
		os.Exit(1)
	}
}
