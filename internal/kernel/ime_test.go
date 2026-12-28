package kernel

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/screen"
)

// TestIMEBridge: what the input method sends goes to the screen, what the
// viewers send goes to the input method, framed.
func TestIMEBridge(t *testing.T) {
	got := make(chan []byte, 1)
	b := &imeBridge{toViewers: func(m []byte) { got <- m }}
	ime, host := net.Pipe()
	defer ime.Close()
	go b.serve(host)
	ime.SetDeadline(time.Now().Add(5 * time.Second))
	frame := func(m []byte) []byte { return append(binary.LittleEndian.AppendUint32(nil, uint32(len(m))), m...) }

	focus := []byte{screen.IMEFocus, 1, 0, 0, 0}
	if _, err := ime.Write(frame(focus)); err != nil {
		t.Fatal(err)
	}
	if m := <-got; !bytes.Equal(m, focus) {
		t.Fatalf("the viewers got %v", m)
	}

	commit := append([]byte{screen.IMECommit}, "かな"...)
	go b.toIME(commit)
	m, err := readIMEMessage(ime)
	if err != nil || !bytes.Equal(m, commit) {
		t.Fatalf("the input method got %q, %v", m, err)
	}
}
