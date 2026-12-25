package models

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

type testRNG struct {
	state uint64
}

func newTestRNG(seed uint64) *testRNG {
	return &testRNG{state: seed}
}

func (r *testRNG) next() uint64 {
	r.state = r.state*6364136223846793005 + 1442695040888963407
	return r.state
}

func (r *testRNG) sym(scale float32) float32 {
	u := uint32(r.next()>>40) & 0xffffff
	return float32((float64(u)/16777216.0 - 0.5) * float64(scale))
}

func (r *testRNG) std() float32 {
	return float32(1.0) + r.sym(0.5)
}

func fillTensor(rng *testRNG, shape []int, scale float32) *Tensor {
	n := 1
	for _, dim := range shape {
		n *= dim
	}
	data := make([]float32, n)
	for i := range data {
		data[i] = rng.sym(scale)
	}
	return &Tensor{Shape: append([]int(nil), shape...), Data: data}
}

func addLinear(rng *testRNG, out Weights, name string, rows, cols int) {
	out[name+".weight"] = fillTensor(rng, []int{rows, cols}, 0.0625)
	out[name+".bias"] = fillTensor(rng, []int{rows}, 0.03125)
}

func addNorm(out Weights, name string, dim int) {
	weight := make([]float32, dim)
	for i := range weight {
		weight[i] = 1
	}
	out[name+".weight"] = &Tensor{Shape: []int{dim}, Data: weight}
	out[name+".bias"] = &Tensor{Shape: []int{dim}, Data: make([]float32, dim)}
}

func addInProj(rng *testRNG, out Weights, name string) {
	out[name+".in_proj_weight"] = fillTensor(rng, []int{3 * DModel, DModel}, 0.0625)
	out[name+".in_proj_bias"] = fillTensor(rng, []int{3 * DModel}, 0.03125)
}

func syntheticRankerWeights() Weights {
	const lowDim, vecDim = 377, 133
	rng := newTestRNG(3)
	out := Weights{}
	addLinear(rng, out, "encoder.lowlevel_net.0", DModel, lowDim)
	addNorm(out, "encoder.lowlevel_net.3", DModel)
	addLinear(rng, out, "encoder.vectors_net.0", DModel, vecDim)
	addNorm(out, "encoder.vectors_net.3", DModel)
	addLinear(rng, out, "encoder.year_net.0", 16, 2)
	addLinear(rng, out, "encoder.proj.0", DModel, 2*DModel+16)
	addNorm(out, "encoder.proj.1", DModel)
	out["pos_emb.weight"] = fillTensor(rng, []int{NCtx, DModel}, 0.03125)
	for layer := 0; layer < 2; layer++ {
		prefix := "ctx_enc.layers." + string(rune('0'+layer))
		addNorm(out, prefix+".norm1", DModel)
		addInProj(rng, out, prefix+".self_attn")
		addLinear(rng, out, prefix+".self_attn.out_proj", DModel, DModel)
		addNorm(out, prefix+".norm2", DModel)
		addLinear(rng, out, prefix+".linear1", 512, DModel)
		addLinear(rng, out, prefix+".linear2", DModel, 512)
	}
	addNorm(out, "ctx_norm", DModel)
	addInProj(rng, out, "cross")
	addLinear(rng, out, "cross.out_proj", DModel, DModel)
	addNorm(out, "cross_norm", DModel)
	addLinear(rng, out, "head.0", DModel, 3*DModel)
	addLinear(rng, out, "head.3", 1, DModel)
	return out
}

func syntheticRankerConfig() RankerConfig {
	const lowDim, vecDim = 377, 133
	rng := newTestRNG(4)
	lowMean := make([]float32, lowDim)
	for i := range lowMean {
		lowMean[i] = rng.sym(0.5)
	}
	lowStd := make([]float32, lowDim)
	for i := range lowStd {
		lowStd[i] = rng.std()
	}
	vecMean := make([]float32, vecDim)
	for i := range vecMean {
		vecMean[i] = rng.sym(0.5)
	}
	vecStd := make([]float32, vecDim)
	for i := range vecStd {
		vecStd[i] = rng.std()
	}
	return RankerConfig{
		Model: RankerModelConfig{
			NCtx: NCtx, DModel: DModel, NHead: NHead, Hidden: DModel, FF: 512,
			Layers: 2, Dropout: 0.1, YearDim: 16, LowDim: lowDim, VectorDim: vecDim,
		},
		LowlevelMean:    lowMean,
		LowlevelStd:     lowStd,
		VectorMean:      vecMean,
		VectorStd:       vecStd,
		LowlevelColumns: columns("l", lowDim),
		VectorColumns:   columns("v", vecDim),
		YearMean:        2000.0,
		YearStd:         15.0,
	}
}

func columns(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = prefix + pad3(i)
	}
	return out
}

func pad3(n int) string {
	digits := []byte{byte('0' + (n/100)%10), byte('0' + (n/10)%10), byte('0' + n%10)}
	return string(digits)
}

func syntheticRanker(t *testing.T) *Ranker {
	t.Helper()
	r, err := NewRanker(syntheticRankerConfig(), syntheticRankerWeights())
	if err != nil {
		t.Fatalf("NewRanker: %v", err)
	}
	return r
}

func syntheticTagger(t *testing.T) *Tagger {
	t.Helper()
	wrng := newTestRNG(6)
	weights := Weights{}
	addLinear(wrng, weights, "net.0", 5, 7)
	addLinear(wrng, weights, "net.3", 4, 5)
	addLinear(wrng, weights, "net.6", 6, 4)

	srng := newTestRNG(7)
	featureMean := make([]float32, 4)
	for i := range featureMean {
		featureMean[i] = srng.sym(0.5)
	}
	featureStd := make([]float32, 4)
	for i := range featureStd {
		featureStd[i] = srng.std()
	}
	vectorMean := make([]float32, 3)
	for i := range vectorMean {
		vectorMean[i] = srng.sym(0.5)
	}
	vectorStd := make([]float32, 3)
	for i := range vectorStd {
		vectorStd[i] = srng.std()
	}
	targetMean := make([]float32, 6)
	for i := range targetMean {
		targetMean[i] = srng.sym(0.5)
	}
	targetStd := make([]float32, 6)
	for i := range targetStd {
		targetStd[i] = srng.std()
	}
	clip := 2.5
	cfg := TaggerConfig{
		Schema:         "tagger-2",
		FeatureColumns: []string{"a", "b", "c", "d"},
		VectorColumns:  []string{"v0", "v1", "v2"},
		Targets:        append([]string(nil), Targets...),
		FeatureMean:    featureMean,
		FeatureStd:     featureStd,
		VectorMean:     vectorMean,
		VectorStd:      vectorStd,
		Clip:           &clip,
		TargetMean:     targetMean,
		TargetStd:      targetStd,
	}
	tagger, err := NewTagger(cfg, weights)
	if err != nil {
		t.Fatalf("NewTagger: %v", err)
	}
	return tagger
}

func readFloat32File(t *testing.T, path string) []float32 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	if len(data)%4 != 0 {
		t.Fatalf("fixture %s length %d is not float32-aligned", path, len(data))
	}
	out := make([]float32, len(data)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[i*4:]))
	}
	return out
}

func maxAbsDiff(got, want []float32) float32 {
	if len(got) != len(want) {
		return float32(math.Inf(1))
	}
	var worst float32
	for i := range got {
		d := got[i] - want[i]
		if d < 0 {
			d = -d
		}
		if d > worst {
			worst = d
		}
	}
	return worst
}

func testFixture(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join("testdata", name)
}

func writeSafetensors(t *testing.T, path string, tensors map[string]*Tensor, dtype string) {
	t.Helper()
	names := make([]string, 0, len(tensors))
	for name := range tensors {
		names = append(names, name)
	}
	sort.Strings(names)
	header := map[string]any{"__metadata__": map[string]string{"format": "spica-test"}}
	var blob bytes.Buffer
	offset := 0
	for _, name := range names {
		tensor := tensors[name]
		nbytes := len(tensor.Data) * 4
		header[name] = map[string]any{
			"dtype":        dtype,
			"shape":        tensor.Shape,
			"data_offsets": []int{offset, offset + nbytes},
		}
		for _, v := range tensor.Data {
			_ = binary.Write(&blob, binary.LittleEndian, v)
		}
		offset += nbytes
	}
	headerBytes, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	var out bytes.Buffer
	_ = binary.Write(&out, binary.LittleEndian, uint64(len(headerBytes)))
	out.Write(headerBytes)
	out.Write(blob.Bytes())
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatalf("write safetensors: %v", err)
	}
}
