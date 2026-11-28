// This file parses global and command flags and detects help requests.
package cli

import (
	"flag"
	"fmt"
	"strings"
)

func hasHelp(args []string) bool {
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			return false
		}
		if arg == "--help" || arg == "-h" {
			return true
		}
		// A string flag may legitimately contain "--help" as its value.
		// Only the two boolean command flags do not consume a next value.
		name, _, equals := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if strings.HasPrefix(arg, "-") && arg != "-" && !equals &&
			name != "password-stdin" && name != "restart-if-needed" {
			index++
		}
	}
	return false
}

// Standard flag stops at the first positional argument. Reorder only known
// flags, preserving value boundaries and "--", to accept Docker-style syntax.
func parseFlags(fs *flag.FlagSet, args []string) error {
	var options, positional []string
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			positional = append(positional, args[index+1:]...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			positional = append(positional, arg)
			continue
		}
		name, _, equals := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		f := fs.Lookup(name)
		if f == nil {
			if name == "h" || name == "help" {
				fs.Usage()
				return flag.ErrHelp
			}
			return fmt.Errorf("unknown flag %s", arg)
		}
		options = append(options, arg)
		boolean, ok := f.Value.(interface{ IsBoolFlag() bool })
		if !equals && !(ok && boolean.IsBoolFlag()) {
			index++
			if index >= len(args) {
				return fmt.Errorf("flag %s requires a value", arg)
			}
			options = append(options, args[index])
		}
	}
	return fs.Parse(append(append(options, "--"), positional...))
}

func extractGlobals(fs *flag.FlagSet, args []string) ([]string, error) {
	var global, remaining []string
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			remaining = append(remaining, args[index:]...)
			break
		}
		name, _, equals := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if !strings.HasPrefix(arg, "-") || fs.Lookup(name) == nil {
			remaining = append(remaining, arg)
			continue
		}
		global = append(global, arg)
		if !equals {
			index++
			if index >= len(args) {
				return nil, fmt.Errorf("flag %s requires a value", arg)
			}
			global = append(global, args[index])
		}
	}
	return remaining, fs.Parse(global)
}

func (c *command) flags(name, usage string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.errOut)
	fs.Usage = func() {
		fmt.Fprintln(c.out, "Usage: veloctl "+usage)
		fs.SetOutput(c.out)
		fs.PrintDefaults()
	}
	return fs
}
