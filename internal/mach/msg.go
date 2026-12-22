//go:build darwin && arm64

package mach

import (
	"encoding/binary"
	"errors"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Messages with port rights and data, and services in the bootstrap
// namespace: what two processes of one login need to pass ports (IOSurfaces,
// in internal/screen) to each other.

const (
	msgBitsComplex  = 0x80000000
	msgTypeMoveSend = 17
	portDescriptor  = 0
	headerSize      = 24
	descriptorSize  = 12
	trailerRoom     = 64
)

var (
	bootOnce           sync.Once
	bootstrapCheckIn   func(bp Port, name *byte, sp *Port) int32
	bootstrapLookUp    func(bp Port, name *byte, sp *Port) int32
	taskGetSpecialPort func(task Port, which int32, port *Port) int32
)

func loadBootstrap() {
	load()
	bootOnce.Do(func() {
		lib := uintptr(purego.RTLD_DEFAULT)
		purego.RegisterLibFunc(&bootstrapCheckIn, lib, "bootstrap_check_in")
		purego.RegisterLibFunc(&bootstrapLookUp, lib, "bootstrap_look_up")
		purego.RegisterLibFunc(&taskGetSpecialPort, lib, "task_get_special_port")
	})
}

func bootstrapPort() (Port, error) {
	var bp Port
	const taskBootstrapPort = 4
	if err := check(taskGetSpecialPort(taskSelf, taskBootstrapPort, &bp)); err != nil {
		return 0, err
	}
	return bp, nil
}

func serviceName(name string) (*byte, error) {
	if len(name) >= 128 { // name_t
		return nil, errors.New("mach: service name too long")
	}
	b := append([]byte(name), 0)
	return &b[0], nil
}

// CheckIn makes name a service of this process in the bootstrap namespace
// (of the login, usually) and returns its receive right. The name goes when
// the process does.
func CheckIn(name string) (Port, error) {
	loadBootstrap()
	bp, err := bootstrapPort()
	if err != nil {
		return 0, err
	}
	defer Deallocate(bp)
	n, err := serviceName(name)
	if err != nil {
		return 0, err
	}
	var p Port
	if err := check(bootstrapCheckIn(bp, n, &p)); err != nil {
		return 0, err
	}
	return p, nil
}

// LookUp returns a send right to the service name.
func LookUp(name string) (Port, error) {
	loadBootstrap()
	bp, err := bootstrapPort()
	if err != nil {
		return 0, err
	}
	defer Deallocate(bp)
	n, err := serviceName(name)
	if err != nil {
		return 0, err
	}
	var p Port
	if err := check(bootstrapLookUp(bp, n, &p)); err != nil {
		return 0, err
	}
	return p, nil
}

// NewPort makes a port with only a receive right.
func NewPort() (Port, error) {
	load()
	var p Port
	if err := check(portAllocate(taskSelf, RightReceive, &p)); err != nil {
		return 0, err
	}
	return p, nil
}

// ReleaseReceive drops a receive right (of NewPort or CheckIn).
func ReleaseReceive(p Port) {
	load()
	portModRefs(taskSelf, p, RightReceive, -1)
}

// Dead reports whether a send right's port has lost its receiver.
func Dead(p Port) bool {
	load()
	var t uint32
	if portType(taskSelf, p, &t) != 0 {
		return true
	}
	const deadName = 1 << 20 // MACH_PORT_TYPE_DEAD_NAME
	return t&deadName != 0
}

// Msg is a message: an ID, data, and send rights.
type Msg struct {
	ID    int32
	Data  []byte
	Ports []Port // sent as copies; received ones are the receiver's to release
	Reply Port   // a receive right whose send right goes along (MAKE_SEND); received: that send right
}

// SendMsg sends m to the send right dest, waiting at most timeoutMS for room
// in its queue (< 0: forever).
func SendMsg(dest Port, m *Msg, timeoutMS int) error {
	load()
	n := headerSize
	if len(m.Ports) > 0 {
		n += 4 + descriptorSize*len(m.Ports)
	}
	dataOff := n
	n += 4 + len(m.Data)
	n = (n + 3) &^ 3
	buf := make([]byte, n)
	le := binary.LittleEndian
	bits := uint32(msgTypeCopySend)
	if m.Reply != 0 {
		bits |= msgTypeMakeSend << 8
	}
	if len(m.Ports) > 0 {
		bits |= msgBitsComplex
		le.PutUint32(buf[headerSize:], uint32(len(m.Ports)))
		for i, p := range m.Ports {
			d := buf[headerSize+4+descriptorSize*i:]
			le.PutUint32(d, p)
			le.PutUint32(d[8:], uint32(msgTypeCopySend)<<16|portDescriptor<<24)
		}
	}
	le.PutUint32(buf[dataOff:], uint32(len(m.Data)))
	copy(buf[dataOff+4:], m.Data)
	*(*Header)(unsafe.Pointer(&buf[0])) = Header{Bits: bits, Size: uint32(n), Remote: dest, Local: m.Reply, ID: m.ID}
	opt, to := int32(sendMsg), uint32(0)
	if timeoutMS >= 0 {
		opt |= sendTimeout
		to = uint32(timeoutMS)
	}
	return check(machMsg(unsafe.Pointer(&buf[0]), opt, uint32(n), 0, 0, to, 0))
}

// ReceiveMsg receives a message of SendMsg on the receive right port.
// timeoutMS < 0 waits forever.
func ReceiveMsg(port Port, max int, timeoutMS int) (*Msg, error) {
	buf := make([]byte, max+headerSize+4+trailerRoom+descriptorSize*16)
	size, err := Receive(buf, port, timeoutMS)
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	h := (*Header)(unsafe.Pointer(&buf[0]))
	m := &Msg{ID: h.ID, Reply: h.Remote}
	off := headerSize
	if h.Bits&msgBitsComplex != 0 {
		count := int(le.Uint32(buf[off:]))
		off += 4
		for i := 0; i < count; i++ {
			d := buf[off:]
			if le.Uint32(d[8:])>>24 == portDescriptor {
				m.Ports = append(m.Ports, le.Uint32(d))
			}
			off += descriptorSize
		}
	}
	if off+4 > size {
		return m, nil
	}
	dn := int(le.Uint32(buf[off:]))
	if off+4+dn > size {
		Destroy(buf)
		return nil, errors.New("mach: bad message")
	}
	m.Data = append([]byte(nil), buf[off+4:off+4+dn]...)
	return m, nil
}
