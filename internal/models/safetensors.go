package models

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

// safetensorsTensor is one tensor of a safetensors file.
type safetensorsTensor struct {
	DType string
	Shape []int
	// Data holds the tensor's values as little-endian bytes.
	Data []byte
}

// readSafetensors parses a safetensors file. The format is an 8-byte
// little-endian header length, a JSON header and then the tensor bytes.
func readSafetensors(data []byte) (map[string]safetensorsTensor, error) {
	if len(data) < 8 {
		return nil, errors.New("safetensors file is too short")
	}
	headerLen := int(binary.LittleEndian.Uint64(data))
	if headerLen <= 0 || headerLen > len(data)-8 {
		return nil, errors.New("safetensors header length is invalid")
	}
	var header map[string]struct {
		DType       string  `json:"dtype"`
		Shape       []int   `json:"shape"`
		DataOffsets []int64 `json:"data_offsets"`
	}
	if err := json.Unmarshal(data[8:8+headerLen], &header); err != nil {
		return nil, fmt.Errorf("parsing the safetensors header: %w", err)
	}
	tensors := make(map[string]safetensorsTensor, len(header))
	// The header also holds a "__metadata__" entry with file-wide information.
	delete(header, "__metadata__")
	for name, entry := range header {
		if len(entry.DataOffsets) != 2 {
			return nil, fmt.Errorf("tensor %q has data offsets %v, want two", name, entry.DataOffsets)
		}
		start, end := 8+headerLen+int(entry.DataOffsets[0]), 8+headerLen+int(entry.DataOffsets[1])
		if start < 8+headerLen || end > len(data) || start > end {
			return nil, fmt.Errorf("tensor %q has data offsets outside the file", name)
		}
		tensors[name] = safetensorsTensor{DType: entry.DType, Shape: entry.Shape, Data: data[start:end]}
	}
	return tensors, nil
}

// check fails unless the tensor has the given type and its bytes cover its shape.
func (t safetensorsTensor) check(dtype string, valueSize int) error {
	count := 1
	for _, dim := range t.Shape {
		count *= dim
	}
	if t.DType != dtype || len(t.Data) != count*valueSize {
		return fmt.Errorf("tensor of type %s with shape %v holds %d bytes, want %d values of type %s",
			t.DType, t.Shape, len(t.Data), count, dtype)
	}
	return nil
}

func (t safetensorsTensor) values(dtype string, valueSize int, decode func([]byte) int64) ([]int64, error) {
	if err := t.check(dtype, valueSize); err != nil {
		return nil, err
	}
	values := make([]int64, len(t.Data)/valueSize)
	for i := range values {
		values[i] = decode(t.Data[i*valueSize:])
	}
	return values, nil
}

// Float32s returns the values of a float32 tensor.
func (t safetensorsTensor) Float32s() ([]float32, error) {
	raw, err := t.values("F32", 4, func(b []byte) int64 { return int64(binary.LittleEndian.Uint32(b)) })
	if err != nil {
		return nil, err
	}
	values := make([]float32, len(raw))
	for i, bits := range raw {
		values[i] = math.Float32frombits(uint32(bits))
	}
	return values, nil
}

// Int32s returns the values of an int32 tensor.
func (t safetensorsTensor) Int32s() ([]int32, error) {
	raw, err := t.values("I32", 4, func(b []byte) int64 { return int64(int32(binary.LittleEndian.Uint32(b))) })
	if err != nil {
		return nil, err
	}
	values := make([]int32, len(raw))
	for i, v := range raw {
		values[i] = int32(v)
	}
	return values, nil
}

// Int64s returns the values of an int64 tensor.
func (t safetensorsTensor) Int64s() ([]int64, error) {
	return t.values("I64", 8, func(b []byte) int64 { return int64(binary.LittleEndian.Uint64(b)) })
}

// Int8s returns the values of an int8 tensor.
func (t safetensorsTensor) Int8s() ([]int8, error) {
	raw, err := t.values("I8", 1, func(b []byte) int64 { return int64(int8(b[0])) })
	if err != nil {
		return nil, err
	}
	values := make([]int8, len(raw))
	for i, v := range raw {
		values[i] = int8(v)
	}
	return values, nil
}
