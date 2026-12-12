def patch(p, pairs):
    s = open(p, encoding='utf-8').read()
    for old, new in pairs:
        assert old in s, (p, old)
        s = s.replace(old, new, 1)
    open(p, 'w', encoding='utf-8').write(s)

patch('internal/kernel/kernel.go', [
    ("\tshmAtt        map[uint64]*shmSeg\n", "\tshmAtt        map[uint64]*shmSeg\n\ttimers        *timerTable\n"),
    ("\tp.detachAllShm()\n\tif !p.mmShared {", "\tp.detachAllShm()\n\tp.stopTimers()\n\tif !p.mmShared {"),
])
patch('internal/kernel/syscall.go', [
    ("\tif r, ok := t.ipcSyscall(nr, a0, a1, a2, a3); ok {",
     "\tif r, ok := t.timerSyscall(nr, a0, a1, a2, a3); ok {\n\t\treturn r\n\t}\n\tif r, ok := t.ipcSyscall(nr, a0, a1, a2, a3); ok {"),
])
patch('internal/kernel/proc.go', [
    ("\tp.FDs.Exec()\n", "\tp.FDs.Exec()\n\tp.stopTimers()\n"),
])
print("ok")
