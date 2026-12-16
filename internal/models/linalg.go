package models

import (
	"fmt"
	"math"
)

// Matrix is a row-major float32 matrix.
type Matrix struct {
	Rows int
	Cols int
	Data []float32
}

// NewMatrix wraps data as a rows x cols matrix without copying it.
func NewMatrix(rows, cols int, data []float32) (*Matrix, error) {
	if rows < 0 || cols < 0 {
		return nil, fmt.Errorf("matrix dimensions must be non-negative: (%d, %d)", rows, cols)
	}
	if len(data) != rows*cols {
		return nil, fmt.Errorf("matrix shape (%d, %d) needs %d values, got %d",
			rows, cols, rows*cols, len(data))
	}
	return &Matrix{Rows: rows, Cols: cols, Data: data}, nil
}

// MatrixFromRows builds a contiguous matrix from row slices.
func MatrixFromRows(rows [][]float32) (*Matrix, error) {
	if len(rows) == 0 {
		return &Matrix{}, nil
	}
	cols := len(rows[0])
	for i, row := range rows {
		if len(row) != cols {
			return nil, fmt.Errorf("row %d has %d values, expected %d", i, len(row), cols)
		}
	}
	data := make([]float32, len(rows)*cols)
	for i, row := range rows {
		copy(data[i*cols:(i+1)*cols], row)
	}
	return &Matrix{Rows: len(rows), Cols: cols, Data: data}, nil
}

// MatrixFromFloat16LE decodes a rows x cols little-endian float16 block.
func MatrixFromFloat16LE(rows, cols int, data []byte) (*Matrix, error) {
	if rows < 0 || cols < 0 || len(data) != rows*cols*2 {
		return nil, fmt.Errorf("float16 block of %d bytes does not fit (%d, %d)",
			len(data), rows, cols)
	}
	values, err := DecodeFloat16LE(data)
	if err != nil {
		return nil, err
	}
	return &Matrix{Rows: rows, Cols: cols, Data: values}, nil
}

// MatrixFromFloat16 builds a matrix from binary16 values.
func MatrixFromFloat16(rows, cols int, bits []uint16) (*Matrix, error) {
	if rows < 0 || cols < 0 || len(bits) != rows*cols {
		return nil, fmt.Errorf("float16 values (%d) do not fit (%d, %d)", len(bits), rows, cols)
	}
	return &Matrix{Rows: rows, Cols: cols, Data: Float16ToFloat32(bits)}, nil
}

// Row returns the i-th row (a view into Data).
func (m *Matrix) Row(i int) []float32 {
	return m.Data[i*m.Cols : (i+1)*m.Cols]
}

// Clone copies the matrix data.
func (m *Matrix) Clone() *Matrix {
	if m == nil {
		return nil
	}
	data := make([]float32, len(m.Data))
	copy(data, m.Data)
	return &Matrix{Rows: m.Rows, Cols: m.Cols, Data: data}
}

func getTensor(weights Weights, name string) (*Tensor, error) {
	tensor, ok := weights[name]
	if !ok || tensor == nil {
		return nil, missingWeightsf("missing tensor %s", name)
	}
	if tensor.Numel() != len(tensor.Data) {
		return nil, missingWeightsf("%s: shape %v does not match %d values",
			name, tensor.Shape, len(tensor.Data))
	}
	return tensor, nil
}

// linearRange computes x @ weight[wRowOffset:wRowOffset+outRows].T + bias.
func linearRange(x *Matrix, weight *Tensor, weightName string, wRowOffset, outRows int,
	bias *Tensor, biasName string, biasOffset int) (*Matrix, error) {
	if x == nil {
		return nil, fmt.Errorf("%s: nil input matrix", weightName)
	}
	if len(weight.Shape) != 2 {
		return nil, missingWeightsf("%s: expected a 2-D weight, got shape %v", weightName, weight.Shape)
	}
	nIn := weight.Shape[1]
	if x.Cols != nIn {
		return nil, fmt.Errorf("%s: input has %d columns, weight takes %d", weightName, x.Cols, nIn)
	}
	if wRowOffset < 0 || outRows < 0 || wRowOffset+outRows > weight.Shape[0] {
		return nil, missingWeightsf("%s: rows %d..%d out of range for shape %v",
			weightName, wRowOffset, wRowOffset+outRows, weight.Shape)
	}
	if bias == nil || len(bias.Shape) != 1 {
		return nil, missingWeightsf("%s: expected a 1-D bias", biasName)
	}
	if biasOffset < 0 || biasOffset+outRows > bias.Shape[0] || bias.Shape[0] != len(bias.Data) {
		return nil, missingWeightsf("%s: bias %d..%d out of range for shape %v",
			biasName, biasOffset, biasOffset+outRows, bias.Shape)
	}
	if len(weight.Data) < (wRowOffset+outRows)*nIn {
		return nil, missingWeightsf("%s: data shorter than shape %v", weightName, weight.Shape)
	}

	out := &Matrix{Rows: x.Rows, Cols: outRows, Data: make([]float32, x.Rows*outRows)}
	if x.Rows == 0 || outRows == 0 {
		return out, nil
	}
	biasSlice := bias.Data[biasOffset : biasOffset+outRows]
	for i := 0; i < x.Rows; i++ {
		xRow := x.Data[i*nIn : (i+1)*nIn]
		row := out.Data[i*outRows : (i+1)*outRows]
		j := 0
		for ; j+4 <= outRows; j += 4 {
			w0 := weight.Data[(wRowOffset+j)*nIn : (wRowOffset+j+1)*nIn]
			w1 := weight.Data[(wRowOffset+j+1)*nIn : (wRowOffset+j+2)*nIn]
			w2 := weight.Data[(wRowOffset+j+2)*nIn : (wRowOffset+j+3)*nIn]
			w3 := weight.Data[(wRowOffset+j+3)*nIn : (wRowOffset+j+4)*nIn]
			gemm1x4Impl(xRow, w0, w1, w2, w3, row[j:j+4])
		}
		for ; j < outRows; j++ {
			wRow := weight.Data[(wRowOffset+j)*nIn : (wRowOffset+j+1)*nIn]
			row[j] = dot32(xRow, wRow)
		}
		for j := 0; j < outRows; j++ {
			row[j] += biasSlice[j]
		}
	}
	return out, nil
}

func linear(weights Weights, x *Matrix, prefix string) (*Matrix, error) {
	weight, err := getTensor(weights, prefix+".weight")
	if err != nil {
		return nil, err
	}
	if len(weight.Shape) != 2 {
		return nil, missingWeightsf("%s.weight: expected a 2-D weight, got shape %v",
			prefix, weight.Shape)
	}
	bias, err := getTensor(weights, prefix+".bias")
	if err != nil {
		return nil, err
	}
	return linearRange(x, weight, prefix+".weight", 0, weight.Shape[0],
		bias, prefix+".bias", 0)
}

// layerNorm computes ((x - mean) / sqrt(var + eps)) * weight + bias per row.
func layerNorm(x *Matrix, weight, bias *Tensor) (*Matrix, error) {
	if x == nil {
		return nil, fmt.Errorf("layerNorm: nil input")
	}
	if len(weight.Shape) != 1 || weight.Shape[0] != x.Cols {
		return nil, missingWeightsf("layerNorm weight shape %v does not match %d", weight.Shape, x.Cols)
	}
	if len(bias.Shape) != 1 || bias.Shape[0] != x.Cols {
		return nil, missingWeightsf("layerNorm bias shape %v does not match %d", bias.Shape, x.Cols)
	}
	n := x.Cols
	out := &Matrix{Rows: x.Rows, Cols: n, Data: make([]float32, len(x.Data))}
	for i := 0; i < x.Rows; i++ {
		row := x.Data[i*n : (i+1)*n]
		var sum float32
		for _, v := range row {
			sum += v
		}
		mean := sum / float32(n)
		var sq float32
		for _, v := range row {
			d := v - mean
			sq += d * d
		}
		variance := sq / float32(n)
		denom := float32(math.Sqrt(float64(variance + LayerNormEps)))
		dst := out.Data[i*n : (i+1)*n]
		for j, v := range row {
			z := (v - mean) / denom
			z = z * weight.Data[j]
			z = z + bias.Data[j]
			dst[j] = z
		}
	}
	return out, nil
}

func addMatrices(a, b *Matrix) (*Matrix, error) {
	if a == nil || b == nil || a.Rows != b.Rows || a.Cols != b.Cols {
		return nil, fmt.Errorf("matrix addition needs matching shapes")
	}
	out := &Matrix{Rows: a.Rows, Cols: a.Cols, Data: make([]float32, len(a.Data))}
	for i := range a.Data {
		out.Data[i] = a.Data[i] + b.Data[i]
	}
	return out, nil
}

func tensorNorm(weights Weights, prefix string, dim int, suffix string) (*Tensor, error) {
	tensor, err := getTensor(weights, prefix+suffix)
	if err != nil {
		return nil, err
	}
	if len(tensor.Shape) != 1 || tensor.Shape[0] != dim {
		return nil, missingWeightsf("%s%s: expected shape (%d,), got %v",
			prefix, suffix, dim, tensor.Shape)
	}
	return tensor, nil
}

// attention is multi-head attention with a key-padding mask (true = real token).
func attention(qIn, kv *Matrix, mask []bool, prefix string, weights Weights) (*Matrix, error) {
	if qIn == nil || kv == nil {
		return nil, fmt.Errorf("%s: nil attention input", prefix)
	}
	if qIn.Cols != DModel || kv.Cols != DModel {
		return nil, fmt.Errorf("%s: attention inputs must have %d columns", prefix, DModel)
	}
	inProj, err := getTensor(weights, prefix+".in_proj_weight")
	if err != nil {
		return nil, err
	}
	inBias, err := getTensor(weights, prefix+".in_proj_bias")
	if err != nil {
		return nil, err
	}
	if len(inProj.Shape) != 2 || inProj.Shape[0] != 3*DModel || inProj.Shape[1] != DModel {
		return nil, missingWeightsf("%s.in_proj_weight: expected (%d, %d), got %v",
			prefix, 3*DModel, DModel, inProj.Shape)
	}
	if len(inBias.Shape) != 1 || inBias.Shape[0] != 3*DModel {
		return nil, missingWeightsf("%s.in_proj_bias: expected (%d,), got %v",
			prefix, 3*DModel, inBias.Shape)
	}
	q, err := linearRange(qIn, inProj, prefix+".in_proj_weight", 0, DModel,
		inBias, prefix+".in_proj_bias", 0)
	if err != nil {
		return nil, err
	}
	k, err := linearRange(kv, inProj, prefix+".in_proj_weight", DModel, DModel,
		inBias, prefix+".in_proj_bias", DModel)
	if err != nil {
		return nil, err
	}
	v, err := linearRange(kv, inProj, prefix+".in_proj_weight", 2*DModel, DModel,
		inBias, prefix+".in_proj_bias", 2*DModel)
	if err != nil {
		return nil, err
	}
	n, m := qIn.Rows, kv.Rows
	if len(mask) != m {
		return nil, fmt.Errorf("%s: mask length %d does not match %d keys", prefix, len(mask), m)
	}
	maskAll := true
	for _, keep := range mask {
		if !keep {
			maskAll = false
			break
		}
	}
	attended := &Matrix{Rows: n, Cols: DModel, Data: make([]float32, n*DModel)}
	scores := make([]float32, m)
	negInf := float32(math.Inf(-1))
	for i := 0; i < n; i++ {
		qRow := q.Data[i*DModel : (i+1)*DModel]
		outRow := attended.Data[i*DModel : (i+1)*DModel]
		for h := 0; h < NHead; h++ {
			qh := qRow[h*HeadDim : (h+1)*HeadDim]
			maxScore := negInf
			for j := 0; j < m; j++ {
				kh := k.Data[j*DModel+h*HeadDim : j*DModel+(h+1)*HeadDim]
				score := dot32(qh, kh) * AttnScale
				if !maskAll && !mask[j] {
					score = negInf
				}
				scores[j] = score
				if score > maxScore {
					maxScore = score
				}
			}
			var sumExp float32
			for j := 0; j < m; j++ {
				p := float32(math.Exp(float64(scores[j] - maxScore)))
				scores[j] = p
				sumExp += p
			}
			for j := 0; j < m; j++ {
				weight := scores[j] / sumExp
				vRow := v.Data[j*DModel+h*HeadDim : j*DModel+(h+1)*HeadDim]
				for d := 0; d < HeadDim; d++ {
					outRow[h*HeadDim+d] += weight * vRow[d]
				}
			}
		}
	}
	outProj, err := getTensor(weights, prefix+".out_proj.weight")
	if err != nil {
		return nil, err
	}
	outBias, err := getTensor(weights, prefix+".out_proj.bias")
	if err != nil {
		return nil, err
	}
	if len(outProj.Shape) != 2 || outProj.Shape[0] != DModel || outProj.Shape[1] != DModel {
		return nil, missingWeightsf("%s.out_proj.weight: expected (%d, %d), got %v",
			prefix, DModel, DModel, outProj.Shape)
	}
	if len(outBias.Shape) != 1 || outBias.Shape[0] != DModel {
		return nil, missingWeightsf("%s.out_proj.bias: expected (%d,), got %v",
			prefix, DModel, outBias.Shape)
	}
	return linearRange(attended, outProj, prefix+".out_proj.weight", 0, DModel,
		outBias, prefix+".out_proj.bias", 0)
}
