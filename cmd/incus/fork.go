package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	cli "github.com/lxc/incus/v6/internal/cmd"
	"github.com/lxc/incus/v6/internal/i18n"
	"github.com/lxc/incus/v6/shared/api"
)

type cmdFork struct {
	global *cmdGlobal
}

// Command returns a cobra.Command for use with (*cobra.Command).AddCommand.
func (c *cmdFork) Command() *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Use = usage("fork", i18n.G("[<remote>:]<instance> <new-instance>"))
	cmd.Short = i18n.G("Live-fork a running virtual machine")
	cmd.Long = cli.FormatSection(i18n.G("Description"), i18n.G(
		`Live-fork a running virtual machine

The new instance runs on the same server and in the same project. It keeps the
source's memory and gets its own root volume and private network.
Only instance drivers that support live fork accept the request.`))
	cmd.Example = cli.FormatSection("", i18n.G(
		`incus fork v1 v1-copy
    Create the running instance v1-copy from the running instance v1.`))
	cmd.RunE = c.Run

	cmd.ValidArgsFunction = func(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) == 0 {
			return c.global.cmpInstances(toComplete)
		}

		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	return cmd
}

// Run runs the actual command logic.
func (c *cmdFork) Run(cmd *cobra.Command, args []string) error {
	conf := c.global.conf

	// Quick checks.
	exit, err := c.global.checkArgs(cmd, args, 2, 2)
	if exit {
		return err
	}

	remote, name, err := conf.ParseRemote(args[0])
	if err != nil {
		return err
	}

	if strings.Contains(args[1], ":") {
		return errors.New(i18n.G("The new instance is created on the source's server; give it a name without a remote"))
	}

	d, err := conf.GetInstanceServer(remote)
	if err != nil {
		return err
	}

	op, err := d.ForkInstance(name, api.InstanceForkPost{Name: args[1]})
	if err != nil {
		return err
	}

	err = op.Wait()
	if err != nil {
		return err
	}

	if !c.global.flagQuiet {
		fmt.Printf(i18n.G("Forked %s to %s")+"\n", name, args[1])
	}

	return nil
}
