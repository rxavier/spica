// Package reflatten rebuilds the feature store from saved extractor JSON dumps.
package reflatten

import (
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rxavier/spica/internal/analyzer"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/models"
)

type Result struct {
	Dumps          int `json:"dumps"`
	Features       int `json:"features"`
	UnmatchedDumps int `json:"unmatched_dumps"`
	Embedded       int `json:"embedded"`
}

func readDump(path string) (map[string]any, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	data, err := io.ReadAll(gz)
	gz.Close()
	f.Close()
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func validateDump(path string) error {
	doc, err := readDump(path)
	if err != nil {
		return err
	}
	if _, _, err := analyzer.Flatten(doc); err != nil {
		return err
	}
	_, _, err = analyzer.FlattenVectors(doc)
	return err
}

func Run(limit int, resetDims bool, log func(string)) (Result, error) {
	if log == nil {
		log = func(string) {}
	}
	conn, err := features.Connect("", true, false)
	if err != nil {
		return Result{}, err
	}
	defer conn.Close()
	result, err := rebuildFeatures(conn, limit, resetDims, log)
	if err != nil {
		return result, err
	}
	rankerDir, err := models.FetchRanker(config.RankerDir, log)
	if err != nil {
		return result, err
	}
	ranker, err := models.LoadRanker(rankerDir)
	if err != nil {
		return result, err
	}
	model, err := models.RankerModelID(rankerDir)
	if err != nil {
		return result, err
	}
	embedded, err := analyzer.EmbedPending(conn, ranker, model, 0)
	if err != nil {
		return result, err
	}
	result.Embedded = embedded
	return result, nil
}

func rebuildFeatures(conn *sql.DB, limit int, resetDims bool, log func(string)) (Result, error) {
	if resetDims && limit > 0 {
		return Result{}, fmt.Errorf("--reset-dims cannot be combined with a partial --limit run")
	}
	rows, err := conn.Query("SELECT track_id, audio_md5, year FROM track_features")
	if err != nil {
		return Result{}, err
	}
	type target struct {
		trackID string
		year    int
	}
	byMD5 := map[string][]target{}
	for rows.Next() {
		var trackID, md5 string
		var year int
		if err := rows.Scan(&trackID, &md5, &year); err != nil {
			rows.Close()
			return Result{}, err
		}
		if md5 != "" {
			byMD5[md5] = append(byMD5[md5], target{trackID, year})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Result{}, err
	}
	var dumps []string
	if err := filepath.WalkDir(config.ExtractDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".json.gz") {
			dumps = append(dumps, path)
		}
		return nil
	}); err != nil {
		return Result{}, fmt.Errorf("scan %s: %w", config.ExtractDir, err)
	}
	sort.Strings(dumps)
	if len(dumps) == 0 {
		return Result{}, fmt.Errorf("no extractor dumps found in %s", config.ExtractDir)
	}
	if resetDims {
		if err := validateDump(dumps[0]); err != nil {
			return Result{}, fmt.Errorf("validate %s before resetting dimensions: %w", dumps[0], err)
		}
		if _, err := conn.Exec("DELETE FROM feature_dims"); err != nil {
			return Result{}, err
		}
	}
	result := Result{}
	for _, path := range dumps {
		name := filepath.Base(path)
		md5 := strings.SplitN(name, ".", 2)[0]
		targets := byMD5[md5]
		if len(targets) == 0 {
			result.UnmatchedDumps++
			continue
		}
		doc, err := readDump(path)
		if err != nil {
			return result, err
		}
		names, low, err := analyzer.Flatten(doc)
		if err != nil {
			return result, err
		}
		vecNames, vec, err := analyzer.FlattenVectors(doc)
		if err != nil {
			return result, err
		}
		if err := features.RegisterDimensions(conn, names, vecNames); err != nil {
			return result, err
		}
		for _, t := range targets {
			f := features.Feature{
				TrackID: t.trackID, Lowlevel: low, Vectors: vec,
				Year: t.year, MD5: md5, ReplayGain: analyzer.ReplayGain(doc),
			}
			if err := features.Save(conn, f); err != nil {
				return result, err
			}
			result.Features++
		}
		result.Dumps++
		if limit > 0 && result.Dumps >= limit {
			break
		}
	}
	return result, nil
}

// Main is the `spica-worker reflatten` command.
func Main(args []string) int {
	fs := flag.NewFlagSet("reflatten", flag.ContinueOnError)
	limit := fs.Int("limit", 0, "stop after this many dumps (0 = all)")
	resetDims := fs.Bool("reset-dims", false, "delete the dimension registry first")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	result, err := Run(*limit, *resetDims, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	data, _ := json.MarshalIndent(result, "", " ")
	fmt.Println(string(data))
	return 0
}
