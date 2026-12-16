// Package reflatten rebuilds the feature store from saved extractor JSON dumps.
package reflatten

import (
	"compress/gzip"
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

func Run(limit int, resetDims bool, log func(string)) (Result, error) {
	if log == nil {
		log = func(string) {}
	}
	conn, err := features.Connect("", true, false)
	if err != nil {
		return Result{}, err
	}
	defer conn.Close()
	if resetDims {
		if _, err := conn.Exec("DELETE FROM feature_dims"); err != nil {
			return Result{}, err
		}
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
	_ = filepath.WalkDir(config.ExtractDir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".json.gz") {
			dumps = append(dumps, path)
		}
		return nil
	})
	sort.Strings(dumps)
	result := Result{}
	for _, path := range dumps {
		name := filepath.Base(path)
		md5 := strings.SplitN(name, ".", 2)[0]
		targets := byMD5[md5]
		if len(targets) == 0 {
			result.UnmatchedDumps++
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			return result, err
		}
		gz, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			return result, err
		}
		data, err := io.ReadAll(gz)
		gz.Close()
		f.Close()
		if err != nil {
			return result, err
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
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
				Year: t.year, MD5: md5,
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
