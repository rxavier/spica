package audit

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/state"
)

// Main is the `spica audit` command.
func Main(args []string) int {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	stationID := fs.String("station", "all", "station id")
	limit := fs.Int("limit", 0, "only the newest N picks (0 = all)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	stations, err := config.LoadStations("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var selected []*config.Station
	if *stationID == "" || *stationID == "all" {
		selected = stations
	} else {
		have := make([]string, 0, len(stations))
		for _, st := range stations {
			have = append(have, st.ID)
			if st.ID == *stationID {
				selected = append(selected, st)
			}
		}
		if len(selected) == 0 {
			fmt.Fprintf(os.Stderr, "no station %q; have %v\n", *stationID, have)
			return 2
		}
	}
	conn, err := state.Conn()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	lib := picker.NewLibrary(conn)
	results := make([]Result, 0, len(selected))
	for _, station := range selected {
		result, err := Run(station, lib, *limit)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		results = append(results, result)
	}
	if *asJSON {
		var value any
		if len(results) == 1 {
			value = results[0].JSON()
		} else {
			items := make([]map[string]any, len(results))
			for i, result := range results {
				items[i] = result.JSON()
			}
			value = items
		}
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(string(data))
		return 0
	}
	for _, result := range results {
		fmt.Print(result.Text())
	}
	return 0
}
