//go:build amd64 || arm64

package helper

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	vulkanLib     = "libvulkan.so.1"
	vkTypeCPU     = 4
	vkMaxDevices  = 16
	vkPropsSize   = 1024 // VkPhysicalDeviceProperties has 824 bytes
	vkStructInst  = 1    // VK_STRUCTURE_TYPE_INSTANCE_CREATE_INFO
	vkIncomplete  = 5
	vkInstInfoLen = 64
)

// vulkanDevices returns the names of the Vulkan devices that the render
// server will find. virglrenderer starts without any, and the guest would
// only see that there are none; so the reason is looked for here.
func vulkanDevices() (string, error) {
	h, err := purego.Dlopen(vulkanLib, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return "", fmt.Errorf("no Vulkan loader: %w; %s", err, howToInstall)
	}
	var create func(info, alloc, inst unsafe.Pointer) int32
	var enumerate func(inst uintptr, n *uint32, devs *uintptr) int32
	var properties func(dev uintptr, props unsafe.Pointer)
	var destroy func(inst uintptr, alloc uintptr)
	for _, f := range []struct {
		fn   any
		name string
	}{{&create, "vkCreateInstance"}, {&enumerate, "vkEnumeratePhysicalDevices"}, {&properties, "vkGetPhysicalDeviceProperties"}, {&destroy, "vkDestroyInstance"}} {
		sym, err := purego.Dlsym(h, f.name)
		if err != nil {
			return "", err
		}
		purego.RegisterFunc(f.fn, sym)
	}
	info := make([]uint64, vkInstInfoLen/8)
	info[0] = vkStructInst
	var inst uintptr
	if ret := create(unsafe.Pointer(&info[0]), nil, unsafe.Pointer(&inst)); ret != 0 {
		return "", noDevice(fmt.Sprintf("vkCreateInstance: %d", ret))
	}
	defer destroy(inst, 0)
	n, devs := uint32(vkMaxDevices), make([]uintptr, vkMaxDevices)
	if ret := enumerate(inst, &n, &devs[0]); ret != 0 && ret != vkIncomplete {
		return "", noDevice(fmt.Sprintf("vkEnumeratePhysicalDevices: %d", ret))
	}
	if n == 0 {
		return "", noDevice("no device")
	}
	var names []string
	gpu := false
	for _, d := range devs[:n] {
		p := make([]byte, vkPropsSize)
		properties(d, unsafe.Pointer(&p[0]))
		name, typ := deviceName(p)
		gpu = gpu || typ != vkTypeCPU
		names = append(names, name)
	}
	if node := closedNode(); !gpu && node != "" {
		fmt.Fprintf(os.Stderr, "bacon: --gpus: Vulkan finds no GPU, only %s: you may not open %s (join its group, mostly render, and log in again)\n", strings.Join(names, ", "), node)
	}
	return strings.Join(names, ", "), nil
}

func noDevice(why string) error {
	if node := closedNode(); node != "" {
		return fmt.Errorf("Vulkan finds no GPU (%s): you may not open %s (join its group, mostly render, and log in again)", why, node)
	}
	return errors.New("Vulkan finds no GPU (" + why + "): install its driver (mesa-vulkan-drivers, or NVIDIA's)")
}

// closedNode returns a GPU's device file that the user may not open, if
// there are any and none can be opened.
func closedNode() string {
	nodes, _ := filepath.Glob("/dev/dri/renderD*")
	closed := ""
	for _, n := range nodes {
		f, err := os.OpenFile(n, os.O_RDWR, 0)
		if err == nil {
			f.Close()
			return ""
		}
		if os.IsPermission(err) {
			closed = n
		}
	}
	return closed
}

// deviceName takes the name and type from a VkPhysicalDeviceProperties.
func deviceName(p []byte) (string, uint32) {
	name := p[20 : 20+256]
	if i := bytes.IndexByte(name, 0); i >= 0 {
		name = name[:i]
	}
	return string(name), binary.LittleEndian.Uint32(p[16:])
}
