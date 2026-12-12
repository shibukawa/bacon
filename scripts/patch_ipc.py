import re

def patch(p, pairs):
    s = open(p, encoding='utf-8').read()
    for old, new in pairs:
        assert old in s, (p, old)
        s = s.replace(old, new, 1)
    open(p, 'w', encoding='utf-8').write(s)

patch('internal/kernel/kernel.go', [
    ("\tptsInode    *vfs.Inode\n", "\tptsInode    *vfs.Inode\n\tipcs        *ipcState\n"),
    ("\tDone          chan struct{} // closed when the process exits\n",
     "\tDone          chan struct{} // closed when the process exits\n\tshmAtt        map[uint64]*shmSeg\n"),
    ("\tp.FDs.Release()\n\tif !p.mmShared {", "\tp.FDs.Release()\n\tp.detachAllShm()\n\tif !p.mmShared {"),
])
patch('internal/kernel/syscall.go', [
    ("\tif r, ok := t.fsSyscall(nr, a0, a1, a2, a3, a4, a5); ok {",
     "\tif r, ok := t.ipcSyscall(nr, a0, a1, a2, a3); ok {\n\t\treturn r\n\t}\n\tif r, ok := t.fsSyscall(nr, a0, a1, a2, a3, a4, a5); ok {"),
])
patch('internal/kernel/proc.go', [
    ("\t\t\tnp.MM = child\n", "\t\t\tnp.MM = child\n\t\t\tp.forkShm(np)\n"),
    ("\tp.FDs.Exec()\n", "\tp.FDs.Exec()\n\tif !sharedOld {\n\t\tp.detachAllShm()\n\t}\n"),
])
print("ok")
