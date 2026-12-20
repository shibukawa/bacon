package winevent

// On Linux, events go to the systemd journal in its native protocol: one
// datagram of fields to journald's socket each, no library needed. They are
// written after "bacon install events", which leaves a file in BACON_HOME, as
// on Windows: a build runs thousands of programs, which nobody asked to see in
// the journal.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/image"
)

// ErrNotElevated is never returned here: the setting is the user's.
var ErrNotElevated = errors.New("administrator rights are required")

// Reading says where the events are, for "bacon install events".
const Reading = "Containers started from now on report to the systemd journal.\n" +
	"Read it with: journalctl --user -t bacon (journalctl -t bacon where the journal is not kept on disk)"

// socketPath is journald's socket for the native protocol.
var socketPath = "/run/systemd/journal/socket"

// markerName is the file in BACON_HOME that turns the events on.
const markerName = "events"

// Kinds of events, for journalctl MESSAGE_ID=... and BACON_EVENT=...
const (
	idStarted = "aca5dc5657ec4375bf9ff46f17e59c96"
	idExited  = "67fe82f30ba7449e821d468516b6ea41"
	idRefused = "d501aed300fe4c928067052e09904714"
)

// Priorities of syslog.
const (
	priWarning = 4
	priInfo    = 6
)

var journal struct {
	once sync.Once
	fd   int // connected to the journal, -1 while the events are off
}

// Open decides for the rest of the process whether its containers report to
// the journal (root is BACON_HOME), and connects to the journal if so. The
// process of a container calls it before it confines itself: Landlock then
// takes away connecting to sockets by path. Without it the first event
// decides.
func Open(root string) {
	journal.once.Do(func() { journal.fd = dial(root) })
}

func journalFD() int {
	Open(image.DefaultRoot())
	return journal.fd
}

// dial returns a socket connected to the journal, -1 if the events are off or
// there is no journal. It does not block: an event that does not fit in
// journald's queue is lost, and the container goes on.
func dial(root string) int {
	if _, err := os.Stat(filepath.Join(root, markerName)); err != nil {
		return -1
	}
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return -1
	}
	if err := unix.Connect(fd, &unix.SockaddrUnix{Name: socketPath}); err != nil {
		unix.Close(fd)
		return -1
	}
	return fd
}

// ProcessStarted reports that a Linux process began to run a program. The
// arguments are left out because they may contain passwords.
func ProcessStarted(c *Container, pid, parent int, uid uint32, exe string) {
	if fd := journalFD(); fd >= 0 {
		exe = printable(exe)
		send(fd, append(containerFields(c, idStarted, "start", priInfo,
			fmt.Sprintf("Container %s (%s) started %s.", printable(c.Name), printable(c.Image), exe)),
			field{"BACON_PID", strconv.Itoa(pid)}, field{"BACON_PARENT_PID", strconv.Itoa(parent)},
			field{"BACON_UID", strconv.FormatUint(uint64(uid), 10)}, field{"BACON_EXE", exe}))
	}
}

// ProcessExited reports the end of a Linux process. signal is 0 unless one
// killed it.
func ProcessExited(c *Container, pid int, exe string, code, signal int) {
	if fd := journalFD(); fd >= 0 {
		exe = printable(exe)
		send(fd, append(containerFields(c, idExited, "exit", priInfo,
			fmt.Sprintf("%s of container %s (%s) ended with exit code %d, signal %d.", exe, printable(c.Name), printable(c.Image), code, signal)),
			field{"BACON_PID", strconv.Itoa(pid)}, field{"BACON_EXE", exe},
			field{"BACON_EXIT_CODE", strconv.Itoa(code)}, field{"BACON_SIGNAL", strconv.Itoa(signal)}))
	}
}

// APIRefused reports a connection to the Docker Engine API that was dropped.
// pid is the host process that made it, 0 if unknown. It happens in bacon
// serve, which looks at the setting each time, so that it follows "bacon
// install events" without a restart.
func APIRefused(pid uint32, addr, reason string) {
	fd := dial(image.DefaultRoot())
	if fd < 0 {
		return
	}
	defer unix.Close(fd)
	addr, reason = printable(addr), printable(reason)
	send(fd, []field{
		{"MESSAGE", fmt.Sprintf("Refused a connection to the Docker Engine API from %s: %s.", addr, reason)},
		{"MESSAGE_ID", idRefused}, {"PRIORITY", strconv.Itoa(priWarning)},
		{"SYSLOG_IDENTIFIER", "bacon"}, {"BACON_EVENT", "refused"},
		{"BACON_PEER_PID", strconv.FormatUint(uint64(pid), 10)},
		{"BACON_PEER_ADDRESS", addr}, {"BACON_REASON", reason},
	})
}

type field struct{ key, value string }

// containerFields are the fields that every event of a container has. The
// names of the container are those of Docker's journald log driver, so that
// journalctl CONTAINER_NAME=web finds them.
func containerFields(c *Container, id, event string, priority int, message string) []field {
	return []field{
		{"MESSAGE", message}, {"MESSAGE_ID", id}, {"PRIORITY", strconv.Itoa(priority)},
		{"SYSLOG_IDENTIFIER", "bacon"}, {"BACON_EVENT", event},
		{"CONTAINER_NAME", printable(c.Name)}, {"CONTAINER_ID", printable(c.ID)}, {"IMAGE_NAME", printable(c.Image)},
	}
}

// send writes an entry. Losing one, for example because journald is busy, does
// not affect the container.
func send(fd int, fields []field) {
	unix.Write(fd, encode(fields))
}

// encode makes a datagram of journald's native protocol: KEY=value lines, and
// a value with a line break as KEY, a line break, its length (64 bits, little
// endian), the value and a line break.
func encode(fields []field) []byte {
	var b []byte
	for _, f := range fields {
		b = append(b, f.key...)
		if strings.IndexByte(f.value, '\n') < 0 {
			b = append(b, '=')
		} else {
			b = append(b, '\n')
			b = binary.LittleEndian.AppendUint64(b, uint64(len(f.value)))
		}
		b = append(b, f.value...)
		b = append(b, '\n')
	}
	return b
}

// Install turns the events on for containers that start from now on.
func Install() error {
	root := image.DefaultRoot()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(socketPath); err != nil {
		return fmt.Errorf("no systemd journal here (%w)", err)
	}
	return os.WriteFile(filepath.Join(root, markerName),
		[]byte("Containers report to the systemd journal; bacon uninstall events removes this file.\n"), 0o644)
}

// Uninstall turns the events off.
func Uninstall() error {
	err := os.Remove(filepath.Join(image.DefaultRoot(), markerName))
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("the events are not installed")
	}
	return err
}
