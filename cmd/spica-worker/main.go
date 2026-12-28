// Command spica-worker runs background library jobs, including audio analysis.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/rxavier/spica/internal/compare"
	"github.com/rxavier/spica/internal/reflatten"
	"github.com/rxavier/spica/internal/worker"
)

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		os.Exit(runWorker())
	}
	switch args[0] {
	case "worker":
		os.Exit(runWorker())
	case "reflatten":
		os.Exit(reflatten.Main(args[1:]))
	case "compare-extractor":
		os.Exit(compare.Main(args[1:]))
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q (usage: spica-worker [worker|reflatten|compare-extractor])\n", args[0])
		os.Exit(2)
	}
}

func runWorker() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		// Restore default handling so a second signal terminates immediately.
		stop()
	}()
	return worker.MainContext(ctx)
}
