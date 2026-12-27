package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/getbarn/barn/internal/api"
	"github.com/getbarn/barn/internal/plugin"
)

// barnCommand reports whether Barn has its own command called name, which
// wins over a Plugin's. It is set in init, since commands refers to it
// (through `barn plugin add`).
var barnCommand func(name string) bool

func init() {
	barnCommand = func(name string) bool {
		_, ok := commands[name]
		return ok || name == "help"
	}
}

// installedPlugin is the installed Plugin called name, read from the
// Plugins' directory rather than asked of the daemon, so `barn <typo>` says
// it's unknown even when the daemon isn't running.
func installedPlugin(env Env, name string) (plugin.Plugin, bool) {
	h, err := openPlugins(env)
	if err != nil {
		return plugin.Plugin{}, false
	}
	defer h.Close()
	p, ok := h.Plugin(name)
	return p, ok && len(p.Commands) > 0
}

// pluginCommand runs `barn <plugin> [--worktree <name>] <command> [args...]`:
// the daemon runs the Plugin's command in the Worktree and applies the
// effects it returns, and this prints what they did.
func pluginCommand(p plugin.Plugin) func(ctx context.Context, env Env, args []string) error {
	return func(ctx context.Context, env Env, args []string) error {
		fs := newFlags(env, p.Name)
		worktree := worktreeFlag(fs, env)
		// Only --worktree may come before the command: everything after
		// is the command's.
		if len(args) > 0 && (args[0] == "--worktree" || strings.HasPrefix(args[0], "--worktree=")) {
			n := 2
			if strings.Contains(args[0], "=") {
				n = 1
			}
			if err := parseFlags(fs, args[:min(n, len(args))]); err != nil {
				return err
			}
			args = args[min(n, len(args)):]
		}
		if len(args) == 0 {
			printPluginUsage(env.Stderr, p)
			return exitCode{code: exitUsage}
		}
		if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
			printPluginUsage(env.Stdout, p)
			return nil
		}
		if !p.HasCommand(args[0]) {
			return usageError{fmt.Sprintf("Plugin %s has no command %q; `barn %s --help` lists its commands", p.Name, args[0], p.Name)}
		}
		c, err := apiClient(env)
		if err != nil {
			return err
		}
		res, err := c.RunPluginCommand(ctx, p.Name, args[0], api.PluginCommandRequest{Dir: env.Dir, Worktree: worktree(), Args: args[1:]})
		if err != nil {
			return err
		}
		for _, e := range res.Effects {
			io.WriteString(env.Stdout, e.Output)
		}
		for _, w := range res.Warnings {
			fmt.Fprintf(env.Stderr, "barn %s: warning: %s\n", p.Name, w)
		}
		if res.Error != "" {
			return fmt.Errorf("%s: %s", args[0], res.Error)
		}
		return nil
	}
}

// printPluginsUsage lists the installed Plugins that add commands, after
// Barn's own in `barn --help`.
func printPluginsUsage(w io.Writer, env Env) {
	h, err := openPlugins(env)
	if err != nil {
		return
	}
	defer h.Close()
	heading := false
	for _, p := range h.List() {
		if len(p.Commands) == 0 {
			continue
		}
		if barnCommand(p.Name) {
			continue // Barn's own command of the name wins
		}
		if !heading {
			fmt.Fprintln(w)
			fmt.Fprintln(w, "Plugins:")
			heading = true
		}
		fmt.Fprintf(w, "  %-8s Commands from Plugin %s (barn %s --help lists them)\n", p.Name, p.Name, p.Name)
	}
}

// printPluginUsage lists the Plugin's commands, for `barn <plugin> --help`.
func printPluginUsage(w io.Writer, p plugin.Plugin) {
	fmt.Fprintf(w, "Usage: barn %s [--worktree <name>] <command> [args...]\n\n", p.Name)
	fmt.Fprintf(w, "Commands from Plugin %s %s:\n", p.Name, p.Version)
	width := 0
	for _, c := range p.Commands {
		width = max(width, len(c.Name))
	}
	for _, c := range p.Commands {
		fmt.Fprintf(w, "  %-*s  %s\n", width, c.Name, c.Summary)
	}
}
