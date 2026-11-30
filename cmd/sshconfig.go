package cmd

import (
	"github.com/spf13/cobra"

	"github.com/zerlok/hermod/internal/adapters/sshconfig"
)

// sshHostCompletions offers the concrete host aliases of ~/.ssh/config for
// the single remote argument, so the remote is tab-completable. Only the first
// positional argument is completed.
func sshHostCompletions(home func() (string, error)) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		h, err := home()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		hosts, err := sshconfig.Hosts(h)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return hosts, cobra.ShellCompDirectiveNoFileComp
	}
}
