"""Split internal/whp/whp.go into common + arm64 parts."""
import re

src = open('internal/whp/whp.go', encoding='utf-8').read()

def cut(s, start_marker, end_marker):
    i = s.index(start_marker)
    j = s.index(end_marker, i)
    return s[:i] + s[j:], s[i:j]

common_funcs = [
    ('func GetCapability(', '\nfunc Present()'),
    ('func Present() bool {', '\n// IPABits'),
    ('func (p *Partition) setProp(', '\nfunc (p *Partition) Close()'),
    ('func (p *Partition) Close() {', '\nfunc (p *Partition) MapGpa('),
    ('func (p *Partition) MapGpa(', '\nfunc (p *Partition) UnmapGpa('),
    ('func (p *Partition) UnmapGpa(', '\nfunc (p *Partition) CreateVP('),
    ('func (p *Partition) DeleteVP(', '\n// SetRegs sets'),
    ('// SetRegs sets', '\n// SetRegs128 / GetRegs128'),
    ('// SetRegs128 / GetRegs128', '\n// Run runs the VP'),
    ('// Run runs the VP', '\n// Cancel forces'),
]
arm = src
common_parts = []
for a, b in common_funcs:
    arm, part = cut(arm, a, b)
    common_parts.append(part)
# Cancel is last in the file.
i = arm.index('// Cancel forces')
common_parts.append(arm[i:])
arm = arm[:i]

# Header pieces: imports/procs/Error/check go to common.
hdr_start = arm.index('import (')
hdr_end = arm.index('// Capability codes.')
header = arm[hdr_start:hdr_end]
arm = arm[:hdr_start] + arm[hdr_end:]

# Reg type and AnyVP are common.
arm = arm.replace('type Reg uint32\n', '')
arm = arm.replace('// AnyVP is used for partition-wide registers (ID registers).\nconst AnyVP = 0xFFFFFFFF\n', '')
arm = arm.replace('''type Partition struct {
	h   uintptr
	nvp uint32
}''', '')
arm = arm.replace('''// Map flags.
const (
	MapRead    = 1
	MapWrite   = 2
	MapExecute = 4
)
''', '')
arm = arm.replace('// Package whp binds the Windows Hypervisor Platform API (WinHvPlatform.dll)\n// for ARM64 hosts. Definitions follow WinHvPlatformDefs.h (arm64 branch).\n', '')
arm = arm.replace('package whp\n', 'package whp\n\nimport (\n\t"encoding/binary"\n\t"fmt"\n\t"unsafe"\n)\n', 1)
open('internal/whp/whp_arm64.go', 'w', encoding='utf-8').write(arm)

common = '''//go:build windows

// Package whp binds the Windows Hypervisor Platform API (WinHvPlatform.dll).
// Architecture-specific definitions follow WinHvPlatformDefs.h and live in
// whp_arm64.go and whp_amd64.go.
package whp

''' + header + '''
// Reg is a WHV_REGISTER_NAME.
type Reg uint32

// AnyVP is used for partition-wide registers.
const AnyVP = 0xFFFFFFFF

// Map flags.
const (
	MapRead    = 1
	MapWrite   = 2
	MapExecute = 4
)

type Partition struct {
	h   uintptr
	nvp uint32
}

''' + '\n'.join(common_parts)
open('internal/whp/whp_common.go', 'w', encoding='utf-8').write(common)
import os
os.remove('internal/whp/whp.go')
print('ok')
