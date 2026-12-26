package screen

import (
	"bytes"
	"testing"
)

// TestIME: the input method's messages go to every viewer; where the editor
// is goes to those that come later too; the viewers' go to the hook.
func TestIME(t *testing.T) {
	s := NewServer(DefaultMode)
	var toDevice [][]byte
	s.OnIME = func(m []byte) { toDevice = append(toDevice, m) }
	mk := func() (*viewer, *[][]byte) {
		var got [][]byte
		return &viewer{send: func(id int32, data []byte, _ *Buffer) error {
			if id == msgIME {
				got = append(got, append([]byte(nil), data...))
			}
			return nil
		}}, &got
	}
	a, gotA := mk()
	s.addViewer(a)
	focus := []byte{IMEFocus, 1, 0, 0, 0}
	clip := append([]byte{IMEClip}, "コピー"...)
	s.IME(focus)
	s.IME(clip)
	if len(*gotA) != 2 || !bytes.Equal((*gotA)[0], focus) || !bytes.Equal((*gotA)[1], clip) {
		t.Errorf("viewer a got %q", *gotA)
	}
	b, gotB := mk()
	s.addViewer(b)
	if len(*gotB) != 1 || !bytes.Equal((*gotB)[0], focus) {
		t.Errorf("a later viewer got %q", *gotB)
	}
	commit := append([]byte{IMECommit}, "日本語😀"...)
	s.received(a, msgIME, commit)
	if len(toDevice) != 1 || !bytes.Equal(toDevice[0], commit) {
		t.Errorf("to the device: %q", toDevice)
	}
	if m, ok := getIME(commit); !ok || m.Type != IMECommit || string(m.Data) != "日本語😀" {
		t.Errorf("getIME: %+v", m)
	}
}
