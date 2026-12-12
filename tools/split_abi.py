"""One-off refactoring helper: split arch-specific parts of internal/linux/abi.go."""
import re

p = 'internal/linux/abi.go'
s = open(p, encoding='utf-8').read()

# 1. Move the arm64 syscall number block out.
start = s.index('// Syscall numbers (asm-generic, arm64).')
end = s.index(')\n', start) + 2
sys_block = s[start:end]
s = s[:start] + s[end:]

# 2. Move the O_ flags block out (they differ on x86_64).
ostart = s.index('// open flags (arm64 / asm-generic).')
oend = s.index(')\n', ostart) + 2
o_block = s[ostart:oend]
s = s[:ostart] + s[oend:]
open(p, 'w', encoding='utf-8').write(s)

extra = """
	SYS_SEMGET           = 190
	SYS_SEMCTL           = 191
	SYS_SEMTIMEDOP       = 192
	SYS_SEMOP            = 193
	SYS_SHMGET           = 194
	SYS_SHMCTL           = 195
	SYS_SHMAT            = 196
	SYS_SHMDT            = 197
	SYS_TIMER_GETTIME    = 108
	SYS_TIMER_GETOVERRUN = 109
"""
sys_block = sys_block.rstrip()
assert sys_block.endswith(')')
sys_block = sys_block[:-1] + extra + ')\n'
open('internal/linux/sysno_arm64.go', 'w', encoding='utf-8').write(
    '//go:build arm64\n\npackage linux\n\n' + sys_block)
open('internal/linux/oflags_arm64.go', 'w', encoding='utf-8').write(
    '//go:build arm64\n\npackage linux\n\n' + o_block)

# Remove the now-duplicated constants from the kernel package.
for f, names in [('internal/kernel/ipc.go', ['SYS_SEMGET', 'SYS_SEMCTL', 'SYS_SEMTIMEDOP', 'SYS_SEMOP',
                                               'SYS_SHMGET', 'SYS_SHMCTL', 'SYS_SHMAT', 'SYS_SHMDT']),
                 ('internal/kernel/timer.go', ['SYS_TIMER_GETTIME', 'SYS_TIMER_GETOVERRUN'])]:
    t = open(f, encoding='utf-8').read()
    for n in names:
        t = re.sub(r'\n\t' + n + r'\s*=\s*\d+', '', t)
    open(f, 'w', encoding='utf-8').write(t)
print("ok")
