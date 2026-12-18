// Command n2t turns photos of handwritten movie lists into Trakt history.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/hasElvin/notebook2trakt/internal/config"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

type command struct {
	name    string
	summary string
	run     func(ctx context.Context, cfg *config.Config, args []string) error
}

func commands() []command {
	return []command{
		{"auth", "Log in to Trakt and save the token to DATA_DIR", runAuth},
		{"search", `Search Trakt movies: n2t search "green mile"`, runSearch},
		{"extract", "Print Gemini extraction JSON for a page photo", runExtract},
		{"process", "Read a page photo, match it and save it for review (no Trakt writes)", runProcess},
		{"pages", "List stored pages (-show N prints one page)", runPages},
		{"add", "Add one movie to Trakt history (unknown date): n2t add --trakt 546", runAdd},
		{"serve", "Start the web UI", runServe},
		{"version", "Print the version", func(context.Context, *config.Config, []string) error {
			fmt.Println("n2t", version)
			return nil
		}},
	}
}

func main() {
	os.Exit(run())
}

func run() int {
	global := flag.NewFlagSet("n2t", flag.ContinueOnError)
	envFile := global.String("env", ".env", "path to the .env file (ignored if missing)")
	global.Usage = func() { usage(global) }
	if err := global.Parse(os.Args[1:]); err != nil {
		return 2
	}
	if global.NArg() == 0 {
		usage(global)
		return 2
	}

	name, args := global.Arg(0), global.Args()[1:]
	var cmd *command
	for _, c := range commands() {
		if c.name == name {
			cmd = &c
			break
		}
	}
	if cmd == nil {
		fmt.Fprintf(os.Stderr, "n2t: unknown command %q\n\n", name)
		usage(global)
		return 2
	}

	cfg, err := config.Load(*envFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "n2t:", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := cmd.run(ctx, cfg, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(os.Stderr, "n2t:", err)
		return 1
	}
	return 0
}

func usage(fs *flag.FlagSet) {
	out := fs.Output()
	_, _ = fmt.Fprintf(out, "n2t %s — notebook photos → Trakt history\n\nUsage: n2t [-env .env] <command> [flags]\n\nCommands:\n", version)
	for _, c := range commands() {
		_, _ = fmt.Fprintf(out, "  %-8s %s\n", c.name, c.summary)
	}
	_, _ = fmt.Fprintln(out, "\nGlobal flags:")
	fs.PrintDefaults()
}

var errNotYet = errors.New("not implemented yet")

func runServe(context.Context, *config.Config, []string) error {
	return fmt.Errorf("serve: %w (milestone 5)", errNotYet)
}
