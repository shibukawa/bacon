package shim

import "github.com/shibukawa/tct/internal/httptap"

// OnFile sets who is told about files that go through HTTP connections of the
// container while KeepFiles is called. f must not block.
func (s *Shim) OnFile(f func(httptap.File)) {
	s.mu.Lock()
	s.onFile = f
	s.mu.Unlock()
}

// KeepFiles makes the container keep such files for some seconds. Whoever is
// interested calls it every second. The files are in memory at first and then
// in dir, with the names of httptap.Name.
func (s *Shim) KeepFiles(dir string) { s.conn.send(message{Op: opKeep, Dir: dir}) }

// OnTalk sets who gets the pieces of talks while KeepTalks is called. f must not
// block.
func (s *Shim) OnTalk(f func(httptap.Talk)) {
	s.mu.Lock()
	s.onTalk = f
	s.mu.Unlock()
}

// KeepTalks makes the container pass on talks for some seconds. Whoever is
// interested calls it every second.
func (s *Shim) KeepTalks() { s.conn.send(message{Op: opTalks}) }

// ForgetFiles drops the files that are in memory.
func (s *Shim) ForgetFiles() { s.conn.send(message{Op: opKeep}) }

// File returns the content of a file that is in memory.
func (s *Shim) File(id uint64) ([]byte, error) {
	b := []byte{}
	for {
		r, err := s.call(message{Op: opContent, File: id, Size: len(b)}, nil)
		if err != nil {
			return nil, err
		}
		if b = append(b, r.Data...); len(b) >= r.Size || len(r.Data) == 0 {
			return b, nil
		}
	}
}
