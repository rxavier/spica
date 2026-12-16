// Command spica is the picker, the console and the operator CLI.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/rxavier/spica/internal/app"
	"github.com/rxavier/spica/internal/audit"
	"github.com/rxavier/spica/internal/bootstrap"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/liqgen"
	"github.com/rxavier/spica/internal/models"
	"github.com/rxavier/spica/internal/simulate"
)

func main() {
	args := os.Args[1:]
	command := "serve"
	if len(args) > 0 {
		command = args[0]
		args = args[1:]
	}
	switch command {
	case "serve", "app":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := app.Run(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "bootstrap", "init":
		if _, err := bootstrap.Ensure(true); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "liqgen":
		os.Exit(liqgen.Main())
	case "models":
		os.Exit(models.CLI(args, os.Stdout, os.Stderr))
	case "audit":
		app.Wire()
		if err := features.EnsureExistingStore(); err != nil {
			fmt.Fprintln(os.Stderr, "analysis store migration:", err)
		}
		os.Exit(audit.Main(args))
	case "simulate":
		app.Wire()
		if err := features.EnsureExistingStore(); err != nil {
			fmt.Fprintln(os.Stderr, "analysis store migration:", err)
		}
		os.Exit(simulate.Main(args))
	case "-h", "--help", "help":
		fmt.Println("usage: spica [serve|bootstrap|liqgen|models <status|sync|rollback>|audit|simulate]")
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", command)
		os.Exit(2)
	}
}
