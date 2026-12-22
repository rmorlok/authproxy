package main

import (
	"os"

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
	rootCmd.AddCommand(cmdSignJwt())
	rootCmd.AddCommand(cmdVerifyJwt())
	rootCmd.AddCommand(cmdSigningProxy())
	rootCmd.AddCommand(cmdProxy())
	rootCmd.AddCommand(cmdSignMarketplaceLoginUrl())
	rootCmd.AddCommand(cmdMarketplaceLoginRedirect())

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}
