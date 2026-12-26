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
	var station *config.Station
	have := make([]string, 0, len(stations))
	for _, st := range stations {
		have = append(have, st.ID)
		if st.ID == *stationID {
			station = st
		}
	}
	if station == nil {
		fmt.Fprintf(os.Stderr, "no station %q; have %v\n", *stationID, have)
		return 2
	}
	conn, err := state.Conn()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	result, err := Run(station, picker.NewLibrary(conn), *limit)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *asJSON {
		data, _ := json.MarshalIndent(result.JSON(), "", "  ")
		fmt.Println(string(data))
		return 0
	}
	fmt.Print(result.Text())
	return 0
}
