// Package compare compares two extractor binaries scalar by scalar across runs.
package compare

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/rxavier/spica/internal/analyzer"
)

const (
	DefaultRuns      = 5
	DefaultTolerance = 0.05
	DefaultEpsilon   = 1e-3
)

type SampleStats struct {
	Median float64
	Low    float64
	High   float64
}

type Over struct {
	Name     string     `json:"name"`
	A        float64    `json:"a"`
	B        float64    `json:"b"`
	Relative float64    `json:"relative"`
	Delta    float64    `json:"delta"`
	RangeA   [2]float64 `json:"range_a"`
	RangeB   [2]float64 `json:"range_b"`
	Floor    float64    `json:"floor"`
}

type Part struct {
	Shared        int      `json:"shared"`
	Missing       []string `json:"missing"`
	Runs          int      `json:"runs"`
	MaxRelative   *float64 `json:"max_relative"`
	MaxRelativeAt string   `json:"max_relative_at,omitempty"`
	MaxAbsolute   *float64 `json:"max_absolute"`
	MaxWithin     *float64 `json:"max_within"`
	Over          []Over   `json:"over"`
	Tolerance     float64  `json:"tolerance"`
	Epsilon       float64  `json:"epsilon"`
}

func median(values []float64) float64 {
	c := append([]float64(nil), values...)
	sort.Float64s(c)
	n := len(c)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return c[n/2]
	}
	return (c[n/2-1] + c[n/2]) / 2
}

func summary(rows [][]float64, indexes []int) []SampleStats {
	out := make([]SampleStats, len(indexes))
	for j, idx := range indexes {
		vals := make([]float64, len(rows))
		minV, maxV := math.Inf(1), math.Inf(-1)
		for i, row := range rows {
			v := row[idx]
			vals[i] = v
			if v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
		}
		out[j] = SampleStats{Median: median(vals), Low: minV, High: maxV}
	}
	return out
}

// CompareSamples compares per-scalar medians, allowing each binary's own range.
func CompareSamples(namesA []string, samplesA [][]float64, namesB []string, samplesB [][]float64,
	tolerance, epsilon float64) Part {
	whereA := map[string]int{}
	whereB := map[string]int{}
	for i, n := range namesA {
		whereA[n] = i
	}
	for i, n := range namesB {
		whereB[n] = i
	}
	shared := make([]string, 0)
	missing := make([]string, 0)
	for n := range whereA {
		if _, ok := whereB[n]; ok {
			shared = append(shared, n)
		} else {
			missing = append(missing, n)
		}
	}
	for n := range whereB {
		if _, ok := whereA[n]; !ok {
			missing = append(missing, n)
		}
	}
	sort.Strings(shared)
	sort.Strings(missing)
	runs := len(samplesA)
	if len(samplesB) > runs {
		runs = len(samplesB)
	}
	part := Part{Shared: len(shared), Missing: missing, Runs: runs,
		Over: []Over{}, Tolerance: tolerance, Epsilon: epsilon}
	if len(shared) == 0 {
		return part
	}
	idxA := make([]int, len(shared))
	idxB := make([]int, len(shared))
	for i, n := range shared {
		idxA[i] = whereA[n]
		idxB[i] = whereB[n]
	}
	statA := summary(samplesA, idxA)
	statB := summary(samplesB, idxB)
	maxRel, maxAbs, maxWithin := 0.0, 0.0, 0.0
	worstIdx := 0
	for i, name := range shared {
		delta := math.Abs(statA[i].Median - statB[i].Median)
		scale := math.Max(math.Max(math.Abs(statA[i].Median), math.Abs(statB[i].Median)), epsilon)
		relative := delta / scale
		floor := epsilon + tolerance*scale
		overlap := math.Max(statA[i].Low, statB[i].Low) <= math.Min(statA[i].High, statB[i].High)
		if !overlap && delta > floor {
			part.Over = append(part.Over, Over{
				Name: name, A: statA[i].Median, B: statB[i].Median,
				Relative: relative, Delta: delta,
				RangeA: [2]float64{statA[i].Low, statA[i].High},
				RangeB: [2]float64{statB[i].Low, statB[i].High},
				Floor:  floor,
			})
		}
		if relative > maxRel {
			maxRel = relative
			worstIdx = i
		}
		if delta > maxAbs {
			maxAbs = delta
		}
		withinA := statA[i].High - statA[i].Low
		withinB := statB[i].High - statB[i].Low
		if withinA > maxWithin {
			maxWithin = withinA
		}
		if withinB > maxWithin {
			maxWithin = withinB
		}
	}
	part.MaxRelative = &maxRel
	part.MaxRelativeAt = shared[worstIdx]
	part.MaxAbsolute = &maxAbs
	part.MaxWithin = &maxWithin
	return part
}

type runData struct {
	names   []string
	vectors []string
	values  [][]float64
	vecs    [][]float64
}

func runSamples(binary, audio string, runs int) (runData, error) {
	tmp, err := os.MkdirTemp("", "spica-compare-*")
	if err != nil {
		return runData{}, err
	}
	defer os.RemoveAll(tmp)
	out := runData{}
	for i := 0; i < runs; i++ {
		output := filepath.Join(tmp, fmt.Sprintf("%d.json", i))
		doc, err := analyzer.Run(binary, audio, output, 15*time.Minute)
		if err != nil {
			return runData{}, err
		}
		names, values, err := analyzer.Flatten(doc)
		if err != nil {
			return runData{}, err
		}
		vnames, vvalues, err := analyzer.FlattenVectors(doc)
		if err != nil {
			return runData{}, err
		}
		if out.names == nil {
			out.names, out.vectors = names, vnames
		} else if !equal(out.names, names) || !equal(out.vectors, vnames) {
			return runData{}, &analyzer.ExtractorError{Msg: "the extractor's descriptor names changed between runs"}
		}
		row := make([]float64, len(values))
		for j, v := range values {
			row[j] = float64(v)
		}
		vrow := make([]float64, len(vvalues))
		for j, v := range vvalues {
			vrow[j] = float64(v)
		}
		out.values = append(out.values, row)
		out.vecs = append(out.vecs, vrow)
	}
	return out, nil
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// CompareBinaries runs both binaries on one audio file and compares outputs.
func CompareBinaries(a, b, audio string, runs int, tolerance, epsilon float64) (map[string]Part, error) {
	da, err := runSamples(a, audio, runs)
	if err != nil {
		return nil, err
	}
	db, err := runSamples(b, audio, runs)
	if err != nil {
		return nil, err
	}
	return map[string]Part{
		"scalars": CompareSamples(da.names, da.values, db.names, db.values, tolerance, epsilon),
		"vectors": CompareSamples(da.vectors, da.vecs, db.vectors, db.vecs, tolerance, epsilon),
	}, nil
}

// Main is the `spica-worker compare-extractor` command.
func Main(args []string) int {
	fs := flag.NewFlagSet("compare-extractor", flag.ContinueOnError)
	runs := fs.Int("runs", DefaultRuns, "runs per binary")
	tolerance := fs.Float64("tolerance", DefaultTolerance, "relative noise floor")
	epsilon := fs.Float64("epsilon", DefaultEpsilon, "absolute floor")
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) < 3 {
		fmt.Fprintln(os.Stderr, "usage: spica-worker compare-extractor A B AUDIO...")
		return 2
	}
	a, b, audios := rest[0], rest[1], rest[2:]
	failures := 0
	report := map[string]map[string]Part{}
	for _, audio := range audios {
		result, err := CompareBinaries(a, b, audio, *runs, *tolerance, *epsilon)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		report[audio] = result
		bad := false
		for _, part := range result {
			if len(part.Missing) > 0 || len(part.Over) > 0 {
				bad = true
			}
		}
		if bad {
			failures++
		}
		if !*asJSON {
			for _, kind := range []string{"scalars", "vectors"} {
				part := result[kind]
				var line string
				if part.MaxRelative == nil {
					line = fmt.Sprintf("no shared %s (%d missing)", kind, len(part.Missing))
				} else {
					line = fmt.Sprintf("%d shared %s, max median relative %.2e at %s, largest observed range %.2e, %d past the gate",
						part.Shared, kind, *part.MaxRelative, part.MaxRelativeAt, *part.MaxWithin, len(part.Over))
				}
				prefix := "ok   "
				if bad {
					prefix = "FAIL "
				}
				fmt.Printf("%s%s: %s (%d runs)\n", prefix, audio, line, part.Runs)
			}
		}
	}
	if *asJSON {
		data, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(data))
	}
	if failures > 0 {
		return 1
	}
	return 0
}
