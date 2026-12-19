package vfs

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
)

// VolumeMeta keeps what the host directory of a volume cannot: the owners,
// modes and extended attributes that containers gave its files. The host
// user owns all files, so without it a volume would lose them when the
// container ends (a database directory that must be 0700 and owned by the
// database user). It is a file next to the directory, read when the volume
// is mounted and written when it is unmounted (FS.Meta).
//
// Only what differs from how host files appear (root, 0755, no extended
// attributes) is kept, by the path in the directory. Several containers may
// use a volume at once: each writes only what it changed, so that the
// changes of others stay.
type VolumeMeta struct {
	File string // where it is kept
	Root string // the host directory of the volume

	mu    sync.Mutex
	files map[string]FileMeta // as read, by path relative to Root with "/"
	moves [][2]string         // renames since, to replay on what is on disk
}

// FileMeta is what VolumeMeta keeps of a file.
type FileMeta struct {
	UID   uint32            `json:"uid,omitempty"`
	GID   uint32            `json:"gid,omitempty"`
	Mode  uint32            `json:"mode"` // permission bits, set-ID and sticky
	Xattr map[string][]byte `json:"xattr,omitempty"`
}

// hostMeta is how a host file appears without VolumeMeta.
var hostMeta = FileMeta{Mode: 0o755}

func (m FileMeta) equal(o FileMeta) bool {
	return m.UID == o.UID && m.GID == o.GID && m.Mode == o.Mode &&
		maps.EqualFunc(m.Xattr, o.Xattr, func(a, b []byte) bool { return string(a) == string(b) })
}

// LoadVolumeMeta reads the metadata of the volume at root from file, which
// need not exist yet.
func LoadVolumeMeta(file, root string) (*VolumeMeta, error) {
	files, err := readVolumeMeta(file)
	if err != nil {
		return nil, err
	}
	return &VolumeMeta{File: file, Root: Resolve(root), files: files}, nil
}

func readVolumeMeta(file string) (map[string]FileMeta, error) {
	files := map[string]FileMeta{}
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &files); err != nil {
		return nil, err
	}
	return files, nil
}

// rel is the key of a host path, or "" if it is not in the volume ("." is
// the top).
func (m *VolumeMeta) rel(host string) string {
	r, err := filepath.Rel(m.Root, host)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(r)
}

// apply gives n, a new node of a host file, what was kept of it.
func (m *VolumeMeta) apply(n *Inode) {
	k := m.rel(n.Host)
	if k == "" || n.IsSymlink() {
		return
	}
	m.mu.Lock()
	fm, ok := m.files[k]
	m.mu.Unlock()
	if !ok {
		return
	}
	n.UID, n.GID = fm.UID, fm.GID
	n.Mode = n.Mode&S_IFMT | fm.Mode&0o7777
	if len(fm.Xattr) > 0 {
		n.Xattr = maps.Clone(fm.Xattr)
	}
}

// Apply gives the top directory of the volume what was kept of it; the
// nodes below get theirs when they are loaded.
func (m *VolumeMeta) Apply(top *Inode) { m.apply(top) }

// moved notes that the host file old is now at path, with all below it.
func (m *VolumeMeta) moved(old, path string) {
	o, p := m.rel(old), m.rel(path)
	if o == "" || p == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.moves = append(m.moves, [2]string{o, p})
	moveKeys(m.files, o, p)
}

// moveKeys renames the key o and those below it to p.
func moveKeys(files map[string]FileMeta, o, p string) {
	for _, k := range slices.Collect(maps.Keys(files)) {
		if k == o || strings.HasPrefix(k, o+"/") {
			v := files[k]
			delete(files, k)
			files[p+k[len(o):]] = v
		}
	}
}

// Save writes what changed in the loaded nodes below top, the top directory
// of the volume, into the file, and forgets files that are gone.
func (m *VolumeMeta) Save(top *Inode) error {
	// The nodes first: loading one takes its lock, then that of m.
	type entry struct {
		key string
		fm  FileMeta
	}
	var now []entry
	seen := map[*Inode]bool{}
	var walk func(n *Inode)
	walk = func(n *Inode) {
		if seen[n] || n.FS != top.FS {
			return
		}
		seen[n] = true
		n.mu.Lock()
		fm := FileMeta{UID: n.UID, GID: n.GID, Mode: n.Mode & 0o7777, Xattr: maps.Clone(n.Xattr)}
		host, link := n.Host, n.IsSymlink()
		var children []*Inode
		if n.loaded {
			children = slices.Collect(maps.Values(n.children))
		}
		n.mu.Unlock()
		if k := m.rel(host); k != "" && !link {
			now = append(now, entry{k, fm})
		}
		for _, c := range children {
			walk(c)
		}
	}
	walk(top)

	m.mu.Lock()
	defer m.mu.Unlock()
	disk, err := readVolumeMeta(m.File)
	if err != nil {
		disk = map[string]FileMeta{}
	}
	for _, mv := range m.moves {
		moveKeys(disk, mv[0], mv[1])
	}
	m.moves = nil
	for _, e := range now {
		was, ok := m.files[e.key]
		if !ok {
			was = hostMeta
		}
		if e.fm.equal(was) {
			continue // as it was read: what another container did stays
		}
		if e.fm.equal(hostMeta) {
			delete(disk, e.key)
		} else {
			disk[e.key] = e.fm
		}
		m.files[e.key] = e.fm
	}
	for k := range disk {
		if _, err := os.Lstat(filepath.Join(m.Root, filepath.FromSlash(k))); err != nil {
			delete(disk, k)
		}
	}
	if len(disk) == 0 {
		if err := os.Remove(m.File); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	b, err := json.Marshal(disk)
	if err != nil {
		return err
	}
	tmp := m.File + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.File)
}
