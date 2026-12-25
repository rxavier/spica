package analyzer

import (
	"compress/gzip"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/tags"
)

// RankerLike is the small slice of the ranker model the analyzer needs.
type RankerLike interface {
	Encode(low []float32, year int, vectors []float32) ([]float32, error)
	LowlevelColumns() []string
	VectorColumns() []string
}

// TaggerLike is the small slice of the tagger model the analyzer needs.
type TaggerLike interface {
	ScoreLow(lowlevel []float32, dims []string, vectors []float32, vectorDims []string) ([]float32, error)
}

type TrackInfo struct {
	ID      string
	Year    int
	MbzYear int
}

// Analyzer turns one downloaded audio file into stored features, tags and embedding.
type Analyzer struct {
	Binary        string
	Ranker        RankerLike
	Tagger        TaggerLike
	Model         string
	TaggerVersion string
	Context       context.Context
	// RunExtractor runs the extractor; overridable in tests.
	RunExtractor func(binary, audio, output string) (map[string]any, error)
}

func (a *Analyzer) runExtractor(binary, audio, output string) (map[string]any, error) {
	if a.RunExtractor != nil {
		return a.RunExtractor(binary, audio, output)
	}
	ctx := a.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return RunContext(ctx, binary, audio, output, 900*time.Second)
}

func FileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func YearFor(t TrackInfo) int {
	if t.MbzYear != 0 {
		return t.MbzYear
	}
	return t.Year
}

func dumpRaw(md5Hex string, doc map[string]any) error {
	if md5Hex == "" {
		return nil
	}
	directory := filepath.Join(config.ExtractDir, md5Hex[:2])
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	target := filepath.Join(directory, md5Hex+".json.gz")
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	f, err := os.CreateTemp(directory, "."+md5Hex+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	gz := gzip.NewWriter(f)
	data, err := json.Marshal(doc)
	if err == nil {
		_, err = gz.Write(data)
	}
	if closeErr := gz.Close(); err == nil {
		err = closeErr
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Analyze extracts, classifies, stores and embeds one downloaded track.
func (a *Analyzer) Analyze(conn *sql.DB, info TrackInfo, audioPath string) (*features.Feature, error) {
	md5Hex, err := FileMD5(audioPath)
	if err != nil {
		return nil, err
	}
	year := YearFor(info)
	var low, vec []float32
	var gain *float64
	var existing *features.Feature
	if md5Hex != "" {
		existing, err = features.FindMD5(conn, md5Hex, "")
		if err != nil {
			return nil, err
		}
	}
	if existing != nil {
		low, gain, vec = existing.Lowlevel, existing.ReplayGain, existing.Vectors
	} else {
		tmp, err := os.MkdirTemp("", "spica-extract-*")
		if err != nil {
			return nil, err
		}
		doc, runErr := a.runExtractor(a.Binary, audioPath, filepath.Join(tmp, "analysis.json"))
		_ = os.RemoveAll(tmp)
		if runErr != nil {
			return nil, runErr
		}
		if err := dumpRaw(md5Hex, doc); err != nil {
			log.Printf("analyzer: raw dump %s: %v", md5Hex, err)
		}
		names, lowVals, err := Flatten(doc)
		if err != nil {
			return nil, err
		}
		vecNames, vecVals, err := FlattenVectors(doc)
		if err != nil {
			return nil, err
		}
		gain = ReplayGain(doc)
		if err := features.RegisterDimensions(conn, names, vecNames); err != nil {
			return nil, err
		}
		low, vec = lowVals, vecVals
	}
	feature := features.Feature{
		TrackID: info.ID, Lowlevel: low, Vectors: vec, Year: year,
		MD5: md5Hex, ReplayGain: gain,
	}
	if err := features.Save(conn, feature); err != nil {
		return nil, err
	}
	if err := a.Tag(conn, &feature); err != nil {
		return nil, err
	}
	if err := a.Embed(conn, &feature); err != nil {
		return nil, err
	}
	return &feature, nil
}

func (a *Analyzer) Tag(conn *sql.DB, feature *features.Feature) error {
	dims, err := features.Dimensions(conn, features.Low)
	if err != nil {
		return err
	}
	vectorDims, err := features.Dimensions(conn, features.VEC)
	if err != nil {
		return err
	}
	values, err := a.Tagger.ScoreLow(feature.Lowlevel, dims, feature.Vectors, vectorDims)
	if err != nil {
		return err
	}
	if len(values) < len(tags.Targets) {
		return fmt.Errorf("tagger returned %d values, expected %d", len(values), len(tags.Targets))
	}
	var arr [tags.TargetCount]float32
	copy(arr[:], values[:len(arr)])
	return features.SaveTags(conn, feature.TrackID, arr, a.TaggerVersion)
}

func (a *Analyzer) Embed(conn *sql.DB, feature *features.Feature) error {
	low, err := features.Select(conn, *feature, a.Ranker.LowlevelColumns())
	if err != nil {
		return err
	}
	vec, err := features.SelectVectors(conn, *feature, a.Ranker.VectorColumns())
	if err != nil {
		return err
	}
	vector, err := a.Ranker.Encode(low, feature.Year, vec)
	if err != nil {
		return err
	}
	return features.SaveEmbedding(conn, feature.TrackID, vector, a.Model, feature.Year)
}

// EmbedPending embeds stored feature rows with no current vector.
func EmbedPending(conn *sql.DB, ranker RankerLike, model string, limit int) (int, error) {
	rows, err := features.EmbeddingTodo(conn, model, "")
	if err != nil {
		return 0, err
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	if len(rows) == 0 {
		return 0, nil
	}
	lowDims, err := features.Dimensions(conn, features.Low)
	if err != nil {
		return 0, err
	}
	vecDims, err := features.Dimensions(conn, features.VEC)
	if err != nil {
		return 0, err
	}
	lowNames := ranker.LowlevelColumns()
	vecNames := ranker.VectorColumns()
	for _, row := range rows {
		low, err := features.SelectFrom(features.DecodeF32(row.Lowlevel), lowDims, lowNames)
		if err != nil {
			return 0, err
		}
		vec, err := features.SelectFrom(features.DecodeF32(row.Vectors), vecDims, vecNames)
		if err != nil {
			return 0, err
		}
		vector, err := ranker.Encode(low, row.Year, vec)
		if err != nil {
			return 0, err
		}
		if err := features.SaveEmbedding(conn, row.TrackID, vector, model, row.Year); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}
