// This file implements network inventory and configuration commands.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"

	"github.com/pktyagi1/veloos/internal/runtime"
)

func (c *command) network(ctx context.Context, args []string) error {
	action, rest := resourceAction(args)
	if action == "help" {
		_, err := fmt.Fprintln(c.out, `Usage: veloctl network list|inspect|create|update|delete
  create NAME --subnet CIDR [--driver nat|ipvlan|macvlan] [flags]
  update NAME -f FILE         Replace the complete network definition
  create -f FILE             Full network JSON; use - for stdin
  inspect NAME               Show the network from the inventory
Run an action with --help for all flags. Update requires no running users;
delete requires no container references, including stopped containers.`)
		return err
	}
	fs := c.flags("network "+action, "network "+action+" [NAME] [flags]")
	if action == "create" || action == "update" {
		input := runtime.NetworkSpec{}
		file := fs.String("f", "", "complete network JSON file, or - for stdin")
		fs.StringVar(&input.Driver, "driver", "nat", "nat, ipvlan or macvlan")
		fs.StringVar(&input.Subnet, "subnet", "", "IPv4 CIDR")
		fs.StringVar(&input.Gateway, "gateway", "", "IPv4 gateway")
		fs.StringVar(&input.RangeStart, "range-start", "", "first automatic address")
		fs.StringVar(&input.RangeEnd, "range-end", "", "last automatic address")
		fs.StringVar(&input.Parent, "parent", "", "host interface for LAN networks")
		fs.IntVar(&input.VLAN, "vlan", 0, "VLAN ID; 0 means untagged")
		if err := parseFlags(fs, rest); err != nil {
			return err
		}
		if *file != "" {
			otherFlags := false
			fs.Visit(func(f *flag.Flag) { otherFlags = otherFlags || f.Name != "f" })
			if otherFlags {
				return errors.New("-f cannot be combined with network configuration flags")
			}
			input = runtime.NetworkSpec{}
			if err := c.readFile(*file, &input); err != nil {
				return err
			}
		}
		name := input.Name
		if action == "update" || *file == "" {
			var err error
			name, err = nameArgument(fs)
			if err != nil {
				return err
			}
			if input.Name != "" && input.Name != name {
				return errors.New("network name in file does not match the command")
			}
			input.Name = name
		} else if fs.NArg() != 0 {
			return errors.New("network create -f takes its name from the file")
		}
		if err := runtime.ValidateNetwork(input); err != nil {
			return err
		}
		method, path := "POST", "/api/v1/networks"
		if action == "update" {
			method, path = "PUT", path+"/"+url.PathEscape(name)
		}
		return c.mutate(ctx, method, path, input, "network", action, name)
	}
	return c.inventoryAction(ctx, "network", "networks", action, fs, rest)
}
