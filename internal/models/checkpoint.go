// Package models holds the safetensors checkpoint reader, the ranker and tagger
// forward passes, and pinned model revision management.
package models

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// MissingWeightsError reports a checkpoint file that is absent or holds a tensor
// the forward pass cannot read.
type MissingWeightsError struct {
	msg string
}

func (e *MissingWeightsError) Error() string { return e.msg }

// MissingWeights is an alias kept for callers that mirror the Python name.
type MissingWeights = MissingWeightsError

func missingWeightsf(format string, args ...any) error {
	return &MissingWeightsError{msg: fmt.Sprintf(format, args...)}
}

// Tensor is one float32 safetensors tensor in row-major order.
type Tensor struct {
	Shape []int
	Data  []float32
}

// Weights maps tensor names (for example "encoder.proj.0.weight") to tensors.
type Weights map[string]*Tensor

// NewTensor wraps data as a tensor without copying it.
func NewTensor(shape []int, data []float32) *Tensor {
	return &Tensor{Shape: append([]int(nil), shape...), Data: data}
}

// Numel is the total number of scalar elements.
func (t *Tensor) Numel() int {
	if t == nil {
		return 0
	}
	n := 1
	for _, d := range t.Shape {
		n *= d
	}
	return n
}

// LoadSafetensors reads a safetensors file into float32 tensors. The header is
// parsed once and each tensor is streamed from its byte range so the file is
// never held in memory wholesale.
func LoadSafetensors(path string) (Weights, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	size := uint64(info.Size())
	var lenBuf [8]byte
	if _, err := io.ReadFull(file, lenBuf[:]); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, fmt.Errorf("%s: truncated safetensors header", path)
		}
		return nil, err
	}
	headerLen := binary.LittleEndian.Uint64(lenBuf[:])
	if headerLen > size-8 {
		return nil, fmt.Errorf("%s: safetensors header length %d exceeds file size", path, headerLen)
	}
	base := uint64(8) + headerLen
	headerBytes := make([]byte, headerLen)
	if _, err := io.ReadFull(file, headerBytes); err != nil {
		return nil, fmt.Errorf("%s: truncated safetensors header: %w", path, err)
	}
	var header map[string]json.RawMessage
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := make(Weights, len(header))
	for name, rawMeta := range header {
		if name == "__metadata__" {
			continue
		}
		var meta struct {
			Dtype       string     `json:"dtype"`
			Shape       *[]int     `json:"shape"`
			DataOffsets *[2]uint64 `json:"data_offsets"`
		}
		if err := json.Unmarshal(rawMeta, &meta); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", path, name, err)
		}
		if meta.Dtype != "F32" {
			return nil, missingWeightsf("%s: %s is %s, expected F32", path, name, meta.Dtype)
		}
		if meta.Shape == nil || meta.DataOffsets == nil {
			return nil, fmt.Errorf("%s: %s has no shape or data_offsets", path, name)
		}
		shape := *meta.Shape
		start, end := meta.DataOffsets[0], meta.DataOffsets[1]
		if start > end || end > size-base {
			return nil, fmt.Errorf("%s: %s data offsets out of range", path, name)
		}
		numel := 1
		for _, dim := range shape {
			if dim < 0 {
				return nil, fmt.Errorf("%s: %s has negative dimension", path, name)
			}
			if dim != 0 && numel > math.MaxInt/dim {
				return nil, fmt.Errorf("%s: %s shape overflows", path, name)
			}
			numel *= dim
		}
		if uint64(numel)*4 != end-start {
			return nil, fmt.Errorf("%s: %s has %d bytes for shape %v", path, name, end-start, shape)
		}
		data := make([]float32, numel)
		offset := int64(base + start)
		if err := readFloat32LE(file, offset, data); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", path, name, err)
		}
		out[name] = &Tensor{Shape: shape, Data: data}
	}
	return out, nil
}

func readFloat32LE(file *os.File, offset int64, out []float32) error {
	const chunkValues = 16 * 1024
	reader := io.NewSectionReader(file, offset, int64(len(out))*4)
	buf := make([]byte, chunkValues*4)
	for i := 0; i < len(out); {
		n := len(out) - i
		if n > chunkValues {
			n = chunkValues
		}
		if _, err := io.ReadFull(reader, buf[:n*4]); err != nil {
			return err
		}
		for j := 0; j < n; j++ {
			out[i+j] = math.Float32frombits(binary.LittleEndian.Uint32(buf[j*4:]))
		}
		i += n
	}
	return nil
}

// OpenFunc downloads a URL and returns its body. Tests replace it with a fake.
type OpenFunc func(url string, timeout time.Duration) (io.ReadCloser, error)

func defaultOpen(url string, timeout time.Duration) (io.ReadCloser, error) {
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: HTTP %s", url, resp.Status)
	}
	return resp.Body, nil
}

func defaultLog(msg string) {
	fmt.Fprintln(os.Stderr, msg)
}

func emitLog(log func(string), msg string) {
	if log != nil {
		log(msg)
		return
	}
	defaultLog(msg)
}

func downloadTo(open OpenFunc, url string, timeout time.Duration, part string) error {
	source, err := open(url, timeout)
	if err != nil {
		return err
	}
	defer source.Close()
	sink, err := os.Create(part)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(sink, source)
	closeErr := sink.Close()
	if copyErr != nil {
		os.Remove(part)
		return copyErr
	}
	if closeErr != nil {
		os.Remove(part)
		return closeErr
	}
	return nil
}

func fetchWithOpen(directory, base string, files []string, timeout time.Duration,
	log func(string), open OpenFunc) (string, error) {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return "", err
	}
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	if open == nil {
		open = defaultOpen
	}
	dirName := filepath.Base(filepath.Clean(directory))
	for _, name := range files {
		target := filepath.Join(directory, name)
		if _, err := os.Stat(target); err == nil {
			continue
		}
		emitLog(log, fmt.Sprintf("%s: downloading %s", dirName, name))
		part := filepath.Join(directory, name+".part")
		if err := downloadTo(open, base+name, timeout, part); err != nil {
			return "", err
		}
		if err := os.Rename(part, target); err != nil {
			os.Remove(part)
			return "", err
		}
	}
	return directory, nil
}

// Fetch downloads published files into directory when they are missing.
func Fetch(directory, base string, files []string, timeout time.Duration,
	log func(string)) (string, error) {
	return fetchWithOpen(directory, base, files, timeout, log, defaultOpen)
}

type modelIDKey struct {
	dir   string
	stats string
}

var (
	modelIDMu    sync.Mutex
	modelIDCache = map[modelIDKey]string{}
)

// ModelID returns a short id for a checkpoint and its preprocessing: the first
// 16 hex characters of sha256 over the concatenated files, cached by mtime/size.
func ModelID(directory string, files []string) (string, error) {
	var b []byte
	paths := make([]string, len(files))
	for i, name := range files {
		paths[i] = filepath.Join(directory, name)
		info, err := os.Stat(paths[i])
		if err != nil {
			return "", err
		}
		b = fmt.Appendf(b, "%d:%d;", info.ModTime().UnixNano(), info.Size())
	}
	key := modelIDKey{dir: directory, stats: string(b)}
	modelIDMu.Lock()
	value, ok := modelIDCache[key]
	modelIDMu.Unlock()
	if ok {
		return value, nil
	}
	digest := sha256.New()
	for _, path := range paths {
		if err := sha256Into(digest, path); err != nil {
			return "", err
		}
	}
	value = hex.EncodeToString(digest.Sum(nil))[:16]
	modelIDMu.Lock()
	modelIDCache[key] = value
	modelIDMu.Unlock()
	return value, nil
}

const (
	sqrt2f    = float32(1.4142135623730951)
	c3275911f = float32(0.3275911)
	c1f       = float32(1.061405429)
	c2f       = float32(1.453152027)
	c3f       = float32(1.421413741)
	c4f       = float32(0.284496736)
	c5f       = float32(0.254829592)
)

// fastExp32 approximates exp(z) for z <= 0 with a range-reduced degree-6
// polynomial (relative error below ~2e-7), avoiding a per-element float64
// math.Exp call in the GELU hot loop.
func fastExp32(z float32) float32 {
	if z < -87 {
		return 0
	}
	const log2e = float32(1.4426950408889634)
	const ln2 = float32(0.6931471805599453)
	nf := float32(math.Floor(float64(z*log2e + 0.5)))
	r := z - nf*ln2
	p := float32(1.0 / 720.0)
	p = p*r + float32(1.0/120.0)
	p = p*r + float32(1.0/24.0)
	p = p*r + float32(1.0/6.0)
	p = p*r + 0.5
	p = p*r + 1.0
	p = p*r + 1.0
	n := int32(nf)
	if n < -126 {
		return 0
	}
	scale := math.Float32frombits(uint32(n+127) << 23)
	return p * scale
}

// erfApprox is erf, Abramowitz-Stegun 7.1.26, in float32 (max error < 5e-7).
// It mirrors the in-place float32 operations of the original numpy port.
func erfApprox(x float32) float32 {
	a := x
	if a < 0 {
		a = -a
	}
	a /= sqrt2f
	t := a * c3275911f
	t += 1
	t = 1 / t
	y := t * c1f
	y -= c2f
	y *= t
	y += c3f
	y *= t
	y -= c4f
	y *= t
	y += c5f
	y *= t
	e := a * a
	e = -e
	y *= fastExp32(e)
	y = 1 - y
	return float32(math.Copysign(float64(y), float64(x)))
}

// geluScalar is exact GELU: 0.5 x (1 + erf(x / sqrt 2)).
func geluScalar(x float32) float32 {
	y := erfApprox(x)
	y += 1
	y *= x
	y *= 0.5
	return y
}

// GELU applies the checkpoint's exact erf-form GELU to a copy of x.
func GELU(x []float32) []float32 {
	out := make([]float32, len(x))
	for i, v := range x {
		out[i] = geluScalar(v)
	}
	return out
}

func geluInPlace(x []float32) {
	for i, v := range x {
		x[i] = geluScalar(v)
	}
}

// Float16BitsToFloat32 converts IEEE 754 binary16 bits to float32.
func Float16BitsToFloat32(h uint16) float32 {
	sign := uint32(h>>15) << 31
	exp := uint32((h >> 10) & 0x1f)
	mant := uint32(h & 0x03ff)
	switch exp {
	case 0:
		if mant == 0 {
			return math.Float32frombits(sign)
		}
		p := uint32(9)
		for mant&(1<<p) == 0 {
			p--
		}
		e := p + 103
		frac := (mant << (23 - p)) & 0x7fffff
		return math.Float32frombits(sign | (e << 23) | frac)
	case 0x1f:
		if mant == 0 {
			return math.Float32frombits(sign | 0x7f800000)
		}
		return math.Float32frombits(sign | 0x7f800000 | (mant << 13))
	default:
		return math.Float32frombits(sign | ((exp + 112) << 23) | (mant << 13))
	}
}

// Float16ToFloat32 converts a slice of binary16 values to float32.
func Float16ToFloat32(bits []uint16) []float32 {
	out := make([]float32, len(bits))
	for i, h := range bits {
		out[i] = Float16BitsToFloat32(h)
	}
	return out
}

// DecodeFloat16LE decodes little-endian float16 bytes (numpy "<f2").
func DecodeFloat16LE(data []byte) ([]float32, error) {
	if len(data)%2 != 0 {
		return nil, fmt.Errorf("float16 blob has odd length %d", len(data))
	}
	out := make([]float32, len(data)/2)
	for i := range out {
		h := binary.LittleEndian.Uint16(data[i*2:])
		out[i] = Float16BitsToFloat32(h)
	}
	return out, nil
}

func roundShiftRight(value uint64, shift uint) uint64 {
	if shift == 0 {
		return value
	}
	half := uint64(1) << (shift - 1)
	mask := (uint64(1) << shift) - 1
	rem := value & mask
	q := value >> shift
	if rem > half || (rem == half && q&1 == 1) {
		q++
	}
	return q
}

// Float32ToFloat16Bits rounds a float32 to IEEE 754 binary16 (round to nearest
// even), matching numpy's float32 -> float16 cast.
func Float32ToFloat16Bits(f float32) uint16 {
	bits := math.Float32bits(f)
	sign := uint16((bits >> 16) & 0x8000)
	exp := int((bits >> 23) & 0xff)
	mant := bits & 0x7fffff
	if exp == 0xff {
		if mant != 0 {
			return sign | 0x7e00 | uint16(mant>>13)
		}
		return sign | 0x7c00
	}
	exp32 := exp - 127
	if exp32 > 15 {
		return sign | 0x7c00
	}
	if exp32 >= -14 {
		halfExp := uint32(exp32 + 15)
		rounded := roundShiftRight(uint64(mant), 13)
		if rounded >= 0x400 {
			rounded = 0
			halfExp++
			if halfExp >= 0x1f {
				return sign | 0x7c00
			}
		}
		return sign | uint16(halfExp<<10) | uint16(rounded)
	}
	if exp32 < -25 {
		return sign
	}
	full := uint64(1<<23) | uint64(mant)
	shift := uint(-exp32 - 1)
	rounded := roundShiftRight(full, shift)
	if rounded >= 0x400 {
		return sign | (1 << 10)
	}
	return sign | uint16(rounded)
}

// Float16FromFloat32 converts a slice of float32 values to binary16 bits.
func Float16FromFloat32(values []float32) []uint16 {
	out := make([]uint16, len(values))
	for i, v := range values {
		out[i] = Float32ToFloat16Bits(v)
	}
	return out
}

// EncodeFloat16LE encodes values as little-endian float16 bytes.
func EncodeFloat16LE(values []float32) []byte {
	out := make([]byte, len(values)*2)
	for i, v := range values {
		binary.LittleEndian.PutUint16(out[i*2:], Float32ToFloat16Bits(v))
	}
	return out
}
