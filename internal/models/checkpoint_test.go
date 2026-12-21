package models

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLoadSafetensors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "model.safetensors")
	want := map[string]*Tensor{
		"encoder.weight": {Shape: []int{2, 3}, Data: []float32{1, -2, 3.5, 0, 0.25, -0.5}},
		"bias":           {Shape: []int{4}, Data: []float32{-1.25, 4, 0, 2.5}},
	}
	writeSafetensors(t, path, want, "F32")
	got, err := LoadSafetensors(path)
	if err != nil {
		t.Fatalf("LoadSafetensors: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d tensors, want %d", len(got), len(want))
	}
	for name, expected := range want {
		tensor, ok := got[name]
		if !ok {
			t.Fatalf("missing tensor %s", name)
		}
		if len(tensor.Shape) != len(expected.Shape) {
			t.Fatalf("%s shape = %v, want %v", name, tensor.Shape, expected.Shape)
		}
		for i := range expected.Shape {
			if tensor.Shape[i] != expected.Shape[i] {
				t.Fatalf("%s shape = %v, want %v", name, tensor.Shape, expected.Shape)
			}
		}
		if len(tensor.Data) != len(expected.Data) {
			t.Fatalf("%s data length = %d, want %d", name, len(tensor.Data), len(expected.Data))
		}
		for i := range expected.Data {
			if tensor.Data[i] != expected.Data[i] {
				t.Fatalf("%s[%d] = %v, want %v", name, i, tensor.Data[i], expected.Data[i])
			}
		}
	}
}

func TestLoadSafetensorsRejectsNonF32(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.safetensors")
	writeSafetensors(t, path, map[string]*Tensor{
		"a": {Shape: []int{1}, Data: []float32{1}},
	}, "F16")
	_, err := LoadSafetensors(path)
	if err == nil {
		t.Fatal("expected an error for a non-F32 tensor")
	}
	var missing *MissingWeightsError
	if !errors.As(err, &missing) {
		t.Fatalf("expected MissingWeights, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "expected F32") {
		t.Fatalf("error %q does not mention F32", err)
	}
}

func TestLoadSafetensorsRejectsTruncatedPayload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.safetensors")
	writeSafetensors(t, path, map[string]*Tensor{
		"a": {Shape: []int{2}, Data: []float32{1, 2}},
	}, "F32")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data[:len(data)-1], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSafetensors(path); err == nil {
		t.Fatal("expected an error for a truncated tensor payload")
	}
}

func TestGELUApproxMatchesExactErf(t *testing.T) {
	const steps = 2000
	var worst float64
	for i := 0; i <= steps; i++ {
		x := float32(-8.0 + 16.0*float64(i)/float64(steps))
		got := float64(geluScalar(x))
		exact := 0.5 * float64(x) * (1.0 + math.Erf(float64(x)/math.Sqrt2))
		if d := math.Abs(got - exact); d > worst {
			worst = d
		}
	}
	if worst >= 1e-6 {
		t.Fatalf("max GELU error = %g, want < 1e-6", worst)
	}
}

func TestGELUDoesNotMutateInput(t *testing.T) {
	in := []float32{-2, -0.5, 0, 0.5, 2}
	orig := append([]float32(nil), in...)
	out := GELU(in)
	for i := range in {
		if in[i] != orig[i] {
			t.Fatalf("input mutated at %d", i)
		}
	}
	for i := range out {
		if out[i] != geluScalar(orig[i]) {
			t.Fatalf("out[%d] = %v, want %v", i, out[i], geluScalar(orig[i]))
		}
	}
}

func TestFloat16Conversion(t *testing.T) {
	negZero := math.Float32frombits(0x80000000)
	halfMinSub := float32(math.Ldexp(1, -24))
	halfMaxSub := float32(1023 * math.Ldexp(1, -24))
	halfMax := float32(65504)
	nan := math.Float32frombits(0x7fc00000)

	table := []struct {
		bits uint16
		want float32
	}{
		{0x0000, 0},
		{0x8000, negZero},
		{0x3c00, 1},
		{0x4000, 2},
		{0xc000, -2},
		{0x3e00, 1.5},
		{0x0001, halfMinSub},
		{0x03ff, halfMaxSub},
		{0x7bff, halfMax},
		{0x7c00, float32(math.Inf(1))},
		{0xfc00, float32(math.Inf(-1))},
	}
	for _, tc := range table {
		got := Float16BitsToFloat32(tc.bits)
		if math.Float32bits(got) != math.Float32bits(tc.want) {
			t.Errorf("0x%04x -> %v (bits %08x), want %v (bits %08x)",
				tc.bits, got, math.Float32bits(got), tc.want, math.Float32bits(tc.want))
		}
	}
	if !math.IsNaN(float64(Float16BitsToFloat32(0x7e00))) {
		t.Fatal("0x7e00 should decode to NaN")
	}
	if bits := Float32ToFloat16Bits(nan); bits&0x7c00 != 0x7c00 || bits&0x3ff == 0 {
		t.Fatalf("NaN encoded as 0x%04x", bits)
	}
	if bits := Float32ToFloat16Bits(float32(math.Inf(1))); bits != 0x7c00 {
		t.Fatalf("+Inf encoded as 0x%04x", bits)
	}
	if bits := Float32ToFloat16Bits(float32(math.Inf(-1))); bits != 0xfc00 {
		t.Fatalf("-Inf encoded as 0x%04x", bits)
	}
	if bits := Float32ToFloat16Bits(negZero); bits != 0x8000 {
		t.Fatalf("-0 encoded as 0x%04x", bits)
	}
	if bits := Float32ToFloat16Bits(1); bits != 0x3c00 {
		t.Fatalf("1 encoded as 0x%04x", bits)
	}
	if bits := Float32ToFloat16Bits(-2); bits != 0xc000 {
		t.Fatalf("-2 encoded as 0x%04x", bits)
	}
	if bits := Float32ToFloat16Bits(halfMinSub); bits != 0x0001 {
		t.Fatalf("min subnormal encoded as 0x%04x", bits)
	}
	if bits := Float32ToFloat16Bits(float32(1e6)); bits != 0x7c00 {
		t.Fatalf("1e6 encoded as 0x%04x", bits)
	}

	values := []float32{0, 1, -2, 1.5, halfMinSub, halfMaxSub, halfMax}
	raw := EncodeFloat16LE(values)
	decoded, err := DecodeFloat16LE(raw)
	if err != nil {
		t.Fatalf("DecodeFloat16LE: %v", err)
	}
	if len(decoded) != len(values) {
		t.Fatalf("decoded %d values, want %d", len(decoded), len(values))
	}
	for i := range values {
		if decoded[i] != values[i] {
			t.Fatalf("round trip value %d = %v, want %v", i, decoded[i], values[i])
		}
	}
	matrix, err := MatrixFromFloat16LE(2, 3, raw[:12])
	if err != nil {
		t.Fatalf("MatrixFromFloat16LE: %v", err)
	}
	if matrix.Rows != 2 || matrix.Cols != 3 || matrix.Data[1] != 1 || matrix.Data[2] != -2 {
		t.Fatalf("unexpected matrix %+v", matrix)
	}
}

func TestModelIDCoversFilesAndIsCached(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, WeightsFile), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := []string{ConfigFile, WeightsFile}
	first, err := ModelID(dir, files)
	if err != nil {
		t.Fatalf("ModelID: %v", err)
	}
	if len(first) != 16 {
		t.Fatalf("model id length = %d, want 16", len(first))
	}
	if _, err := strconv.ParseUint(first, 16, 64); err != nil {
		t.Fatalf("model id %q is not hex: %v", first, err)
	}
	again, err := ModelID(dir, files)
	if err != nil || again != first {
		t.Fatalf("second ModelID = %q, %v; want %q", again, err, first)
	}
	if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte(`{"x": 1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := ModelID(dir, files)
	if err != nil {
		t.Fatalf("ModelID after change: %v", err)
	}
	if changed == first {
		t.Fatal("model id did not change after the config changed")
	}
}

type mapOpen struct {
	files map[string][]byte
	calls []string
}

func (m *mapOpen) open(url string, timeout time.Duration) (io.ReadCloser, error) {
	m.calls = append(m.calls, url)
	parts := strings.Split(url, "/")
	key := parts[len(parts)-2] + "/" + parts[len(parts)-1]
	data, ok := m.files[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func TestFetchDownloadsOnlyMissingFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "model")
	server := &mapOpen{files: map[string][]byte{
		"main/config.json":       []byte(`{"schema":"tagger-1"}`),
		"main/model.safetensors": []byte("weights"),
	}}
	got, err := fetchWithOpen(dir, "https://example.invalid/main/", []string{ConfigFile, WeightsFile},
		time.Second, func(string) {}, server.open)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got != dir {
		t.Fatalf("Fetch returned %q, want %q", got, dir)
	}
	if len(server.calls) != 2 {
		t.Fatalf("Fetch made %d calls, want 2", len(server.calls))
	}
	if data, err := os.ReadFile(filepath.Join(dir, WeightsFile)); err != nil || string(data) != "weights" {
		t.Fatalf("downloaded weights = %q, %v", data, err)
	}
	if err := os.Remove(filepath.Join(dir, ConfigFile)); err != nil {
		t.Fatal(err)
	}
	server.calls = nil
	if _, err := fetchWithOpen(dir, "https://example.invalid/main/", []string{ConfigFile, WeightsFile},
		time.Second, func(string) {}, server.open); err != nil {
		t.Fatalf("second Fetch: %v", err)
	}
	if len(server.calls) != 1 {
		t.Fatalf("second Fetch made %d calls, want 1", len(server.calls))
	}
}
