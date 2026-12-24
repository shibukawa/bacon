package vfs

import . "github.com/shibukawa/bacon/internal/linux"

// Remote is a file system that another program serves (FUSE). Its tree here
// is a cache: the entries of a directory are those looked up so far, which
// Lookup checks with the server and fills in. Names and Entries give what is
// cached and ask nothing. Everything else (creating, removing, reading) the
// kernel asks the server for itself.
type Remote interface {
	// Lookup finds name in the directory dir for c; nil c is the kernel
	// itself. A name that is not there is ENOENT.
	Lookup(c Caller, dir *Inode, name string) (*Inode, error)
	// Readlink returns the target of the symlink n.
	Readlink(c Caller, n *Inode) (string, error)
}

// RemoteNode is the state of a file of a Remote file system.
type RemoteNode interface {
	// Size is the size of the file, as last heard of.
	Size() int64
}

func (n *Inode) remote() Remote {
	if n.FS == nil {
		return nil
	}
	return n.FS.Remote
}

// Lookup is Child for c, which a Remote file system is asked as: its
// errors are those of the server, as EACCES or ENOTCONN, where Child has
// none.
func (n *Inode) Lookup(c Caller, name string) (*Inode, error) {
	if r := n.remote(); r != nil && n.IsDir() {
		return r.Lookup(c, n, name)
	}
	if ch := n.Child(name); ch != nil {
		return ch, nil
	}
	return nil, ENOENT
}

// Cached is the entry name of the directory n as it is in the tree, without
// asking a Remote file system.
func (n *Inode) Cached(name string) *Inode {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.children[name]
}

// CacheChild sets the entry name of the directory n to c, as a Remote file
// system found it: unlike SetChild, it leaves the attributes of n alone,
// which are the server's.
func (n *Inode) CacheChild(name string, c *Inode) {
	n.mu.Lock()
	if old := n.children[name]; old != nil && old.IsDir() {
		treeGen.Add(1)
	}
	if n.children == nil {
		n.children = map[string]*Inode{}
	}
	n.children[name] = c
	if c.IsDir() {
		c.Parent = n
		treeGen.Add(1)
	}
	n.mu.Unlock()
}

// UncacheChild forgets the entry name of the directory n, which a Remote
// file system no longer has, and returns what it was.
func (n *Inode) UncacheChild(name string) *Inode {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.children[name]
	if c == nil {
		return nil
	}
	delete(n.children, name)
	if c.IsDir() {
		treeGen.Add(1)
	}
	return c
}
