package main

import (
	"errors"
	"fmt"
	"strings"

	u "github.com/lxc/incus/v7/cmd/incus/usage"
	cli "github.com/lxc/incus/v7/shared/cmd"
	"github.com/spf13/cobra"

	"github.com/lxc/incus/v7/internal/i18n"
	"github.com/lxc/incus/v7/shared/api"
)

type cmdForkGroup struct {
	global *cmdGlobal
	target string
}

func (c *cmdForkGroup) Command() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fork-group",
		Short: i18n.G("Manage coordinated live forks of virtual machines"),
	}
	cmd.PersistentFlags().StringVar(&c.target, "target", "", i18n.G("Member that hosts the group (required on a cluster)"))
	prepare := &cobra.Command{
		Use:     cli.U("prepare", u.Group.Remote(), u.Instance.List(1)),
		Short:   i18n.G("Start stopped k7d VMs as a group on one member"),
		Long:    i18n.G("Prepare the group before loading workloads. Each VM gets a network index in the order given."),
		Example: "  incus fork-group prepare source server worker1 worker2 --target member1",
		Args:    cobra.MinimumNArgs(2),
		RunE:    c.run,
	}
	fork := &cobra.Command{
		Use:     cli.U("fork", u.Group.Remote(), u.NewName(u.Group), u.NewName(u.Instance).List(1)),
		Short:   i18n.G("Live-fork a prepared group onto an isolated network"),
		Long:    i18n.G("Give one child instance name for each source VM, in the order used to prepare the source group."),
		Example: "  incus fork-group fork source copy copy-server copy-worker1 copy-worker2 --target member1",
		Args:    cobra.MinimumNArgs(3),
		RunE:    c.run,
	}
	remove := &cobra.Command{
		Use:     cli.U("delete", u.Group.Remote()),
		Short:   i18n.G("Delete a child group or dissolve a prepared source group"),
		Long:    i18n.G("Deleting a child group removes its instances and network. Deleting a prepared source group requires deleting its children first. Incus stops the source VMs and keeps their instances and disks."),
		Example: "  incus fork-group delete copy --target member1",
		Args:    cobra.ExactArgs(1),
		RunE:    c.run,
	}
	cmd.AddCommand(prepare, fork, remove)
	return cmd
}

func (c *cmdForkGroup) run(cmd *cobra.Command, args []string) error {
	conf := c.global.conf
	remote, name, err := conf.ParseRemote(args[0])
	if err != nil {
		return err
	}

	if name == "" {
		return errors.New(i18n.G("A group name is required"))
	}

	for _, arg := range args[1:] {
		if arg == "" || strings.Contains(arg, ":") {
			return errors.New(i18n.G("Specify the remote only on the first group name and give a name for every member"))
		}
	}

	req := api.InstanceGroupPost{Action: cmd.Name(), Name: name}
	switch req.Action {
	case "prepare":
		req.Members = args[1:]
	case "fork":
		req.Source = name
		req.Name = args[1]
		req.Children = args[2:]
	}

	server, err := conf.GetInstanceServer(remote)
	if err != nil {
		return err
	}

	if c.target != "" {
		server = server.UseTarget(c.target)
	}

	op, err := server.ApplyInstanceGroup(req)
	if err != nil {
		return err
	}

	err = op.Wait()
	if err != nil {
		return err
	}

	if !c.global.flagQuiet {
		fmt.Fprintln(cmd.OutOrStdout(), req.Name)
	}

	return nil
}
