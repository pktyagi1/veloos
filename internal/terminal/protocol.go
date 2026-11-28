// Package terminal defines the bounded websocket frames shared by VeloOS clients.
package terminal

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
)

const (
	TypeStart byte = iota + 1
	TypeInput
	TypeResize
	TypeCloseStdin
	TypeOutput
	TypeExit
	TypeError

	MaxFrameBytes = 64 * 1024
)

type Start struct {
	Args   []string `json:"args"`
	Term   string   `json:"term,omitempty"`
	Width  uint32   `json:"width"`
	Height uint32   `json:"height"`
}

type Frame struct {
	Type   byte
	Data   []byte
	Width  uint32
	Height uint32
	Code   uint32
}

func EncodeStart(start Start) ([]byte, error) {
	data, err := json.Marshal(start)
	if err != nil {
		return nil, fmt.Errorf("encode terminal start: %w", err)
	}
	if len(data)+1 > MaxFrameBytes {
		return nil, errors.New("terminal start frame exceeds the size limit")
	}
	return append([]byte{TypeStart}, data...), nil
}

func Decode(data []byte) (Frame, error) {
	if len(data) == 0 || len(data) > MaxFrameBytes {
		return Frame{}, errors.New("invalid terminal frame size")
	}
	frame := Frame{Type: data[0], Data: data[1:]}
	switch frame.Type {
	case TypeStart, TypeInput, TypeOutput, TypeError:
	case TypeCloseStdin:
		if len(frame.Data) != 0 {
			return Frame{}, errors.New("invalid close-stdin frame")
		}
	case TypeResize:
		if len(frame.Data) != 8 {
			return Frame{}, errors.New("invalid resize frame")
		}
		frame.Width = binary.BigEndian.Uint32(frame.Data[:4])
		frame.Height = binary.BigEndian.Uint32(frame.Data[4:])
		if frame.Width == 0 || frame.Width > 8192 || frame.Height == 0 || frame.Height > 8192 {
			return Frame{}, errors.New("terminal size must be between 1 and 8192 columns and rows")
		}
	case TypeExit:
		if len(frame.Data) != 4 {
			return Frame{}, errors.New("invalid exit frame")
		}
		frame.Code = binary.BigEndian.Uint32(frame.Data)
	default:
		return Frame{}, errors.New("unknown terminal frame type")
	}
	return frame, nil
}

func EncodeSize(width, height uint32) []byte {
	data := make([]byte, 9)
	data[0] = TypeResize
	binary.BigEndian.PutUint32(data[1:5], width)
	binary.BigEndian.PutUint32(data[5:9], height)
	return data
}

func EncodeExit(code uint32) []byte {
	data := make([]byte, 5)
	data[0] = TypeExit
	binary.BigEndian.PutUint32(data[1:], code)
	return data
}

func EncodeMessage(kind byte, message string) []byte {
	data := make([]byte, 1, len(message)+1)
	data[0] = kind
	return append(data, message...)
}
