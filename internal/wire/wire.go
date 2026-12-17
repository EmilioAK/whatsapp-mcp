// Package wire defines the only communication path across the sandbox boundary.
// A single line is one JSON frame. The parent treats every child frame as untrusted.
package wire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

const (
	MaxCode    = 8 << 10
	MaxArgs    = 4 << 10
	MaxResult  = 16 << 10
	MaxFrame   = 128 << 10
	MaxQueries = 32
	MaxRows    = 500
	MaxBytes   = 512 << 10
)

type Frame struct {
	Op   string          `json:"op"`
	Data json.RawMessage `json:"data"`
}

var ErrFrame = errors.New("invalid or oversized sandbox frame")

func Read(r *bufio.Reader) (Frame, error) {
	line, err := r.ReadSlice('\n')
	if err != nil {
		return Frame{}, ErrFrame
	}
	var f Frame
	if Strict(line, &f) != nil || f.Op == "" || len(f.Data) == 0 {
		return Frame{}, ErrFrame
	}
	return f, nil
}

func Strict(b []byte, target any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return ErrFrame
	}
	if d.Decode(new(any)) != io.EOF {
		return ErrFrame
	}
	return nil
}

func Write(w io.Writer, op string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return ErrFrame
	}
	line, err := json.Marshal(Frame{op, data})
	if err != nil || len(line)+1 > MaxFrame {
		return ErrFrame
	}
	_, err = w.Write(append(line, '\n'))
	return err
}
