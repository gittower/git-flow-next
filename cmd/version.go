package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/gittower/git-flow-next/version"
)

// Version is the version displayed by the version command.
var Version = "2.1.0"

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Show version information",
	Args:  cobra.NoArgs,
	Long:  `Display version information for git-flow-next.`,
	Run: func(cmd *cobra.Command, args []string) {
		// Version number first, then a parenthesized edition marker: the same
		// shape git-flow-avh uses ("1.12.3 (AVH Edition)"), so tooling that
		// parses the first whitespace-separated token works unchanged.
		fmt.Printf("%s (git-flow-next)\n", Version)
		if version.BuildTime != "" {
			fmt.Printf("Build date: %s\n", version.BuildTime)
		}
		if version.GitCommit != "" {
			fmt.Printf("Git commit: %s\n", version.GitCommit)
		}
	},
}

func init() {
	rootCmd.AddCommand(versionCmd)
}
