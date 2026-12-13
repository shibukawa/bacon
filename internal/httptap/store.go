package httptap

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// keepTime is how long files are looked for after a call of Keep.
	keepTime = 5 * time.Second
	// The latest files are in memory, and the others on disk.
	memoryTime  = 30 * time.Second
	memoryBytes = 64 << 20
	// maxHeld is for all that is in memory, with what is on its way. If it is
	// more, files come faster than they can be written, and connections are
	// given up.
	maxHeld = 200 << 20
)

// Store has the files of a container, and passes on its talks.
type Store struct {
	// Found is called for each new file. It must be set before the first use.
	Found func(File)
	// Talked is called for each piece of a talk, also from several goroutines.
	Talked func(Talk)

	until      atomic.Int64 // ns after epoch
	talksUntil atomic.Int64
	held       atomic.Int64 // bytes in memory

	mu    sync.Mutex
	dir   string
	files []*File // in memory, oldest first
	bytes int64
	last  uint64 // ID
	timer bool   // write will run

	writing sync.Mutex
}

var epoch = time.Now()

// Keep makes the store look for files for some seconds; whoever wants them
// calls it every second. After some time in memory they go to dir, with the
// name that Name returns.
func (s *Store) Keep(dir string) {
	s.mu.Lock()
	s.dir = dir
	s.mu.Unlock()
	s.start()
	s.until.Store(int64(time.Since(epoch) + keepTime))
}

func (s *Store) start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == 0 {
		// A later process for the same container must not use an ID again.
		s.last = uint64(rand.Uint32()|1) << 20
	}
}

func (s *Store) id() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last++
	return s.last
}

// Name returns the name of a file in the directory.
func Name(id uint64) string { return strconv.FormatUint(id, 10) }

func (s *Store) wantFiles() bool { return int64(time.Since(epoch)) < s.until.Load() }
func (s *Store) wanted() bool    { return s.wantFiles() || s.wantTalks() }

// Forget drops what is in memory.
func (s *Store) Forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held.Add(-s.bytes)
	s.files, s.bytes = nil, 0
}

func (s *Store) add(f *File) {
	if !s.wantFiles() {
		s.held.Add(-int64(len(f.body)))
		return
	}
	s.mu.Lock()
	s.last++
	f.ID = s.last
	info := *f
	if f.body != nil {
		f.kept = time.Now()
		s.files = append(s.files, f)
		s.bytes += int64(len(f.body))
		if !s.timer {
			s.timer = true
			time.AfterFunc(memoryTime, s.tick)
		}
	}
	full := s.bytes > memoryBytes
	s.mu.Unlock()
	info.body = nil
	s.Found(info)
	if full {
		// This holds up the reader of the connection, not the container. If
		// files come faster than they can be written, see maxHeld.
		s.write(memoryTime)
	}
}

func (s *Store) tick() {
	s.write(memoryTime)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.timer = len(s.files) > 0; s.timer {
		time.AfterFunc(max(time.Second, memoryTime-time.Since(s.files[0].kept)), s.tick)
	}
}

// write moves files that are older than age, and those that are too much, from
// memory to the directory.
func (s *Store) write(age time.Duration) {
	s.writing.Lock()
	defer s.writing.Unlock()
	for {
		s.mu.Lock()
		if len(s.files) == 0 || time.Since(s.files[0].kept) < age && s.bytes <= memoryBytes {
			s.mu.Unlock()
			return
		}
		f, dir := s.files[0], s.dir
		s.mu.Unlock()
		// If this fails, the content is lost: the disk is full, or the
		// server has ended.
		Write(filepath.Join(dir, Name(f.ID)), f.body)
		s.mu.Lock()
		if len(s.files) > 0 && s.files[0] == f { // not if Forget was called
			s.files[0] = nil
			s.files = s.files[1:]
			s.bytes -= int64(len(f.body))
			s.held.Add(-int64(len(f.body)))
		}
		s.mu.Unlock()
	}
}

// Write makes a file that is complete from the moment it has its name.
func Write(name string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(name), "new-*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(f.Name(), name)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// Content returns a file that is in memory.
func (s *Store) Content(id uint64) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.files {
		if f.ID == id {
			return f.body, true
		}
	}
	return nil, false
}
