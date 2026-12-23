package kernel

// The kernel's release and, for Android, its configuration (/proc/config.gz).
// Android checks at boot that the kernel is one its framework compatibility
// matrices name (5.15 or 6.1 for Android 14) and has the configuration they
// ask of it, and says the device has "an internal problem" otherwise. The
// kernel is none of them: it says it is 6.1, and has the configuration that
// the matrices of the image ask of a 6.1 kernel, as GKI kernels do.

import (
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"fmt"
	"slices"
	"strings"
)

const (
	kernelRelease  = "6.12.0-bacon"
	androidRelease = "6.1.0-bacon" // see kernelConfig
	androidKernel  = "6.1."        // the entries of the matrices it takes
)

// release is what uname(2) and /proc say the kernel is.
func (k *Kernel) release() string {
	if k.Android {
		return androidRelease
	}
	return kernelRelease
}

// matrixConfig is a <config> of a compatibility matrix.
type matrixConfig struct {
	Key   string `xml:"key"`
	Value struct {
		Type string `xml:"type,attr"`
		V    string `xml:",chardata"`
	} `xml:"value"`
}

// matrixKernel is a <kernel> of a compatibility matrix: what it asks if the
// configuration has the conditions.
type matrixKernel struct {
	Version    string         `xml:"version,attr"`
	Conditions []matrixConfig `xml:"conditions>config"`
	Configs    []matrixConfig `xml:"config"`
}

// kernelConfig is /proc/config.gz for Android: what the framework's
// compatibility matrices (/system/etc/vintf) ask of the kernel it says it is.
func (k *Kernel) kernelConfig() []byte {
	var matrices [][]byte
	for level := 1; level < 32; level++ {
		if b, err := k.readFile(fmt.Sprintf("/system/etc/vintf/compatibility_matrix.%d.xml", level)); err == nil {
			matrices = append(matrices, b)
		}
	}
	arch := "CONFIG_ARM64"
	if unameMachine == "x86_64" {
		arch = "CONFIG_X86_64"
	}
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	z.Write(configOf(matrices, arch))
	z.Close()
	return out.Bytes()
}

// configOf is the configuration (as .config has it) that the matrices ask of
// an androidKernel kernel for arch (its CONFIG_).
func configOf(matrices [][]byte, arch string) []byte {
	set := map[string]string{arch: "y", "CONFIG_64BIT": "y"}
	var kernels []matrixKernel
	for _, b := range matrices {
		var m struct {
			Kernels []matrixKernel `xml:"kernel"`
		}
		if xml.Unmarshal(b, &m) != nil {
			continue
		}
		for _, kn := range m.Kernels {
			if strings.HasPrefix(kn.Version, androidKernel) {
				kernels = append(kernels, kn)
			}
		}
	}
	// What a group asks counts once its conditions hold; it may make those
	// of another hold.
	done := make([]bool, len(kernels))
	for changed := true; changed; {
		changed = false
		for i, kn := range kernels {
			if done[i] {
				continue
			}
			holds := true
			for _, c := range kn.Conditions {
				if v, ok := set[c.Key]; !ok && c.Value.V != "n" || ok && v != configValue(c) {
					holds = false
				}
			}
			if !holds {
				continue
			}
			for _, c := range kn.Configs {
				set[c.Key] = configValue(c)
			}
			done[i], changed = true, true
		}
	}
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var text bytes.Buffer
	for _, key := range keys {
		if v := set[key]; v == "n" {
			fmt.Fprintf(&text, "# %s is not set\n", key)
		} else {
			fmt.Fprintf(&text, "%s=%s\n", key, v)
		}
	}
	return text.Bytes()
}

// configValue is a value of the matrix as the configuration has it: the
// least of a range, a string quoted.
func configValue(c matrixConfig) string {
	v := strings.TrimSpace(c.Value.V)
	switch c.Value.Type {
	case "range":
		v, _, _ = strings.Cut(v, "-")
	case "string":
		if !strings.HasPrefix(v, `"`) {
			v = `"` + v + `"`
		}
	}
	return v
}
