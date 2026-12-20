package shim

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/lockdown"
	"github.com/shibukawa/bacon/internal/vfs"
)

// The child is confined from its start (container.Prepare) and cannot open
// the files of its bind mounts. It asks the server for them, over two pipes
// of their own: the ones for messages end with the child's input, after which
// it still has to write what the container left.

// pipesVar tells the child the handles of its ends.
const pipesVar = "BACON_HOST_FILES"

type hostRequest struct {
	ID uint64
	vfs.HostRequest
}

type hostReply struct {
	ID uint64
	vfs.HostReply
}

const maxHostMessage = 256 << 10 // paths are at most 64 KB

func writeHost(w io.Writer, v any) error {
	js, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(binary.LittleEndian.AppendUint32(nil, uint32(len(js))), js...))
	return err
}

func readHost(r io.Reader, v any) error {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return err
	}
	size := binary.LittleEndian.Uint32(n[:])
	if size > maxHostMessage {
		return errors.New("shim: message too long")
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// hostFiles is the server's side.
type hostFiles struct {
	requests, replies         *os.File
	childRequests, childReply *os.File // until it has started
	shares                    atomic.Pointer[vfs.HostServer]
}

// prepare makes cmd start with the pipes, if it starts confined.
func (h *hostFiles) prepare(cmd *exec.Cmd) error {
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Token == 0 {
		return nil
	}
	var err error
	if h.requests, h.childRequests, err = os.Pipe(); err != nil {
		return err
	}
	if h.childReply, h.replies, err = os.Pipe(); err != nil {
		h.requests.Close()
		h.childRequests.Close()
		h.requests = nil
		return err
	}
	var v []string
	for _, f := range []*os.File{h.childRequests, h.childReply} {
		hd := f.Fd()
		if err := windows.SetHandleInformation(windows.Handle(hd), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			h.abandon()
			return err
		}
		cmd.SysProcAttr.AdditionalInheritedHandles = append(cmd.SysProcAttr.AdditionalInheritedHandles, syscall.Handle(hd))
		v = append(v, strconv.FormatUint(uint64(hd), 10))
	}
	cmd.Env = append(cmd.Env, pipesVar+"="+strings.Join(v, ","))
	return nil
}

func (h *hostFiles) on() bool { return h.requests != nil }

// abandon closes all pipes of a child that did not start.
func (h *hostFiles) abandon() {
	if h.on() {
		for _, f := range []*os.File{h.requests, h.replies, h.childRequests, h.childReply} {
			f.Close()
		}
		h.requests = nil
	}
}

// serve answers the child, process pid, until it ends.
func (h *hostFiles) serve(pid int) {
	if !h.on() {
		return
	}
	h.childRequests.Close()
	h.childReply.Close()
	proc, err := windows.OpenProcess(windows.PROCESS_DUP_HANDLE, false, uint32(pid))
	if err != nil {
		h.requests.Close()
		h.replies.Close()
		return
	}
	go func() {
		var wg sync.WaitGroup
		var mu sync.Mutex
		defer func() {
			wg.Wait()
			h.requests.Close()
			h.replies.Close()
			windows.CloseHandle(proc)
		}()
		busy := make(chan struct{}, 64)
		for {
			var r hostRequest
			if readHost(h.requests, &r) != nil {
				return
			}
			busy <- struct{}{}
			wg.Go(func() {
				defer func() { <-busy }()
				a := h.answer(proc, r.HostRequest)
				mu.Lock()
				defer mu.Unlock()
				writeHost(h.replies, hostReply{r.ID, a})
			})
		}
	}()
}

func (h *hostFiles) answer(proc windows.Handle, r vfs.HostRequest) vfs.HostReply {
	s := h.shares.Load()
	if s == nil {
		return vfs.HostReply{Err: uint32(windows.ERROR_ACCESS_DENIED)}
	}
	a := s.Do(r)
	if a.Handle != 0 {
		var theirs windows.Handle
		// This closes ours in any case.
		if err := windows.DuplicateHandle(windows.CurrentProcess(), windows.Handle(a.Handle), proc, &theirs, 0, false,
			windows.DUPLICATE_SAME_ACCESS|windows.DUPLICATE_CLOSE_SOURCE); err != nil {
			return vfs.HostReply{Err: uint32(windows.ERROR_ACCESS_DENIED)}
		}
		a.Handle = uint64(theirs)
	}
	return a
}

// share sets the bind mounts that the child gets files of. It returns them
// with the links in their paths followed, which the child cannot do.
func (h *hostFiles) share(binds []container.Bind) []container.Bind {
	if !h.on() {
		return binds
	}
	binds = slices.Clone(binds)
	s := vfs.NewHostServer()
	for i := range binds {
		binds[i].Host = vfs.Resolve(binds[i].Host)
		s = s.With(binds[i].Host, binds[i].ReadOnly)
	}
	h.shares.Store(s)
	return binds
}

// ---- the child ----

// askHost connects the child to the server.
var askHost = sync.OnceValue(func() error {
	reqs, reply, _ := strings.Cut(os.Getenv(pipesVar), ",")
	w, err1 := strconv.ParseUint(reqs, 10, 64)
	r, err2 := strconv.ParseUint(reply, 10, 64)
	if err := errors.Join(err1, err2); err != nil {
		return fmt.Errorf("%s: %w", pipesVar, err)
	}
	// The stubs that run guest code must not inherit them.
	windows.SetHandleInformation(windows.Handle(w), windows.HANDLE_FLAG_INHERIT, 0)
	windows.SetHandleInformation(windows.Handle(r), windows.HANDLE_FLAG_INHERIT, 0)
	out, in := os.NewFile(uintptr(w), "host files"), os.NewFile(uintptr(r), "host files")
	var mu sync.Mutex // also keeps requests whole
	var last uint64
	waiting := map[uint64]chan vfs.HostReply{}
	gone := false
	go func() {
		for {
			var a hostReply
			err := readHost(in, &a)
			mu.Lock()
			if err != nil {
				gone = true
				for _, ch := range waiting {
					close(ch)
				}
				clear(waiting)
				mu.Unlock()
				return
			}
			if ch := waiting[a.ID]; ch != nil {
				delete(waiting, a.ID)
				ch <- a.HostReply
			}
			mu.Unlock()
		}
	}()
	vfs.SetHostBroker(func(q vfs.HostRequest) (vfs.HostReply, error) {
		ch := make(chan vfs.HostReply, 1)
		mu.Lock()
		if gone {
			mu.Unlock()
			return vfs.HostReply{}, io.ErrClosedPipe
		}
		last++
		waiting[last] = ch
		err := writeHost(out, hostRequest{last, q})
		if err != nil {
			delete(waiting, last)
		}
		mu.Unlock()
		if err != nil {
			return vfs.HostReply{}, err
		}
		a, ok := <-ch
		if !ok {
			return a, io.ErrClosedPipe
		}
		return a, nil
	})
	return nil
})

// useHostFiles makes the server open the files of binds, if this process is
// confined.
func useHostFiles(binds []container.Bind) error {
	if !lockdown.Confined() {
		return nil
	}
	if err := askHost(); err != nil {
		return err
	}
	roots := make([]string, len(binds))
	for i, b := range binds {
		roots[i] = b.Host
	}
	vfs.SetHostRoots(roots)
	return nil
}
