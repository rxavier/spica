package models

import (
	"encoding/json"
	"fmt"
	"io"
)

func cliUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: spica models status|sync [ranker|tagger]|rollback <ranker|tagger>")
}

// CLI implements the operator-facing `models status|sync|rollback <kind>`
// commands. args excludes the program and the "models" subcommand. It returns
// the process exit code.
func CLI(args []string, out, errOut io.Writer) int {
	if len(args) == 0 {
		cliUsage(errOut)
		return 2
	}
	switch args[0] {
	case "status":
		if len(args) != 1 {
			cliUsage(errOut)
			return 2
		}
		items, err := Status()
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		for _, item := range items {
			data, err := json.MarshalIndent(item, "", " ")
			if err != nil {
				fmt.Fprintln(errOut, err)
				return 1
			}
			fmt.Fprintln(out, string(data))
		}
		return 0
	case "sync":
		kinds := []string{KindRanker, KindTagger}
		if len(args) == 2 {
			if args[1] != KindRanker && args[1] != KindTagger {
				cliUsage(errOut)
				return 2
			}
			kinds = []string{args[1]}
		} else if len(args) != 1 {
			cliUsage(errOut)
			return 2
		}
		m := DefaultManager()
		log := func(s string) { fmt.Fprintln(out, s) }
		for _, kind := range kinds {
			if _, err := m.syncKind(kind, log); err != nil {
				fmt.Fprintln(errOut, err)
				return 1
			}
		}
		return 0
	case "rollback":
		if len(args) != 2 || (args[1] != KindRanker && args[1] != KindTagger) {
			cliUsage(errOut)
			return 2
		}
		m := DefaultManager()
		log := func(s string) { fmt.Fprintln(out, s) }
		if _, err := m.Rollback(args[1], log); err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		return 0
	default:
		cliUsage(errOut)
		return 2
	}
}
