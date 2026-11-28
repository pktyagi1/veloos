package terminal

import (
	"encoding/binary"
	"encoding/json"
	"reflect"
	"testing"
)

func TestTerminalProtocolFrames(t *testing.T) {
	start, err := EncodeStart(Start{Args: []string{"/bin/sh"}, Width: 100, Height: 40})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(start)
	if err != nil || decoded.Type != TypeStart {
		t.Fatalf("start frame=%+v err=%v", decoded, err)
	}
	var got Start
	if err := json.Unmarshal(decoded.Data, &got); err != nil || !reflect.DeepEqual(got, Start{Args: []string{"/bin/sh"}, Width: 100, Height: 40}) {
		t.Fatalf("start=%+v err=%v", got, err)
	}

	size, err := Decode(EncodeSize(120, 50))
	if err != nil || size.Type != TypeResize || size.Width != 120 || size.Height != 50 {
		t.Fatalf("size=%+v err=%v", size, err)
	}
	exit, err := Decode(EncodeExit(9))
	if err != nil || exit.Type != TypeExit || exit.Code != 9 {
		t.Fatalf("exit=%+v err=%v", exit, err)
	}
	data := EncodeMessage(TypeInput, "hello")
	input, err := Decode(data)
	if err != nil || input.Type != TypeInput || string(input.Data) != "hello" {
		t.Fatalf("input=%+v err=%v", input, err)
	}
}

func TestDecodeRejectsMalformedFrames(t *testing.T) {
	for _, frame := range [][]byte{
		nil,
		{TypeResize},
		{TypeResize, 0, 0, 0, 0, 0, 0, 0, 0},
		{TypeExit, 0},
		{255},
	} {
		if _, err := Decode(frame); err == nil {
			t.Errorf("Decode(%v) succeeded", frame)
		}
	}
	oversized := make([]byte, MaxFrameBytes+1)
	if _, err := Decode(oversized); err == nil {
		t.Fatal("oversized frame accepted")
	}
	size := EncodeSize(10, 20)
	binary.BigEndian.PutUint32(size[1:5], 9000)
	if _, err := Decode(size); err == nil {
		t.Fatal("oversized terminal dimensions accepted")
	}
}
