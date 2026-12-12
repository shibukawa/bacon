"""Generate internal/linux/sysno_amd64.go and kernel/sysnames_{arm64,amd64}.go."""
import re

X86_64 = """
0 read
1 write
2 open
3 close
4 stat
5 fstat
6 lstat
7 poll
8 lseek
9 mmap
10 mprotect
11 munmap
12 brk
13 rt_sigaction
14 rt_sigprocmask
15 rt_sigreturn
16 ioctl
17 pread64
18 pwrite64
19 readv
20 writev
21 access
22 pipe
23 select
24 sched_yield
25 mremap
26 msync
27 mincore
28 madvise
29 shmget
30 shmat
31 shmctl
32 dup
33 dup2
34 pause
35 nanosleep
36 getitimer
37 alarm
38 setitimer
39 getpid
40 sendfile
41 socket
42 connect
43 accept
44 sendto
45 recvfrom
46 sendmsg
47 recvmsg
48 shutdown
49 bind
50 listen
51 getsockname
52 getpeername
53 socketpair
54 setsockopt
55 getsockopt
56 clone
57 fork
58 vfork
59 execve
60 exit
61 wait4
62 kill
63 uname
64 semget
65 semop
66 semctl
67 shmdt
68 msgget
69 msgsnd
70 msgrcv
71 msgctl
72 fcntl
73 flock
74 fsync
75 fdatasync
76 truncate
77 ftruncate
78 getdents
79 getcwd
80 chdir
81 fchdir
82 rename
83 mkdir
84 rmdir
85 creat
86 link
87 unlink
88 symlink
89 readlink
90 chmod
91 fchmod
92 chown
93 fchown
94 lchown
95 umask
96 gettimeofday
97 getrlimit
98 getrusage
99 sysinfo
100 times
101 ptrace
102 getuid
103 syslog
104 getgid
105 setuid
106 setgid
107 geteuid
108 getegid
109 setpgid
110 getppid
111 getpgrp
112 setsid
113 setreuid
114 setregid
115 getgroups
116 setgroups
117 setresuid
118 getresuid
119 setresgid
120 getresgid
121 getpgid
122 setfsuid
123 setfsgid
124 getsid
125 capget
126 capset
127 rt_sigpending
128 rt_sigtimedwait
129 rt_sigqueueinfo
130 rt_sigsuspend
131 sigaltstack
132 utime
133 mknod
135 personality
137 statfs
138 fstatfs
140 getpriority
141 setpriority
142 sched_setparam
143 sched_getparam
144 sched_setscheduler
145 sched_getscheduler
146 sched_get_priority_max
147 sched_get_priority_min
148 sched_rr_get_interval
149 mlock
150 munlock
151 mlockall
152 munlockall
153 vhangup
155 pivot_root
157 prctl
158 arch_prctl
159 adjtimex
160 setrlimit
161 chroot
162 sync
163 acct
164 settimeofday
165 mount
166 umount2
169 reboot
170 sethostname
171 setdomainname
172 iopl
173 ioperm
186 gettid
187 readahead
188 setxattr
189 lsetxattr
190 fsetxattr
191 getxattr
192 lgetxattr
193 fgetxattr
194 listxattr
195 llistxattr
196 flistxattr
197 removexattr
198 lremovexattr
199 fremovexattr
200 tkill
201 time
202 futex
203 sched_setaffinity
204 sched_getaffinity
205 set_thread_area
206 io_setup
207 io_destroy
208 io_getevents
209 io_submit
210 io_cancel
211 get_thread_area
213 epoll_create
216 remap_file_pages
217 getdents64
218 set_tid_address
219 restart_syscall
220 semtimedop
221 fadvise64
222 timer_create
223 timer_settime
224 timer_gettime
225 timer_getoverrun
226 timer_delete
227 clock_settime
228 clock_gettime
229 clock_getres
230 clock_nanosleep
231 exit_group
232 epoll_wait
233 epoll_ctl
234 tgkill
235 utimes
237 mbind
238 set_mempolicy
239 get_mempolicy
240 mq_open
241 mq_unlink
247 waitid
248 add_key
249 request_key
250 keyctl
251 ioprio_set
252 ioprio_get
253 inotify_init
254 inotify_add_watch
255 inotify_rm_watch
257 openat
258 mkdirat
259 mknodat
260 fchownat
261 futimesat
262 newfstatat
263 unlinkat
264 renameat
265 linkat
266 symlinkat
267 readlinkat
268 fchmodat
269 faccessat
270 pselect6
271 ppoll
272 unshare
273 set_robust_list
274 get_robust_list
275 splice
276 tee
277 sync_file_range
278 vmsplice
280 utimensat
281 epoll_pwait
282 signalfd
283 timerfd_create
284 eventfd
285 fallocate
286 timerfd_settime
287 timerfd_gettime
288 accept4
289 signalfd4
290 eventfd2
291 epoll_create1
292 dup3
293 pipe2
294 inotify_init1
295 preadv
296 pwritev
297 rt_tgsigqueueinfo
298 perf_event_open
299 recvmmsg
302 prlimit64
306 syncfs
307 sendmmsg
308 setns
309 getcpu
310 process_vm_readv
311 process_vm_writev
316 renameat2
317 seccomp
318 getrandom
319 memfd_create
322 execveat
324 membarrier
325 mlock2
326 copy_file_range
327 preadv2
328 pwritev2
332 statx
334 rseq
424 pidfd_send_signal
425 io_uring_setup
434 pidfd_open
435 clone3
436 close_range
437 openat2
438 pidfd_getfd
439 faccessat2
441 epoll_pwait2
"""

x86 = [(int(a), b) for a, b in (l.split() for l in X86_64.strip().splitlines())]
assert len({n for n, _ in x86}) == len(x86), "duplicate numbers"

# Names the arm64 table defines must also exist on x86_64.
arm = open('internal/linux/sysno_arm64.go', encoding='utf-8').read()
arm_names = dict((m.group(1), int(m.group(2))) for m in re.finditer(r'\tSYS_([A-Z0-9_]+)\s*=\s*(\d+)', arm))
x86_names = {n.upper(): v for v, n in x86}
missing = sorted(set(arm_names) - set(x86_names))
assert not missing, missing

# Make sure removexattr constants exist on arm64 too.
add_arm = {'REMOVEXATTR': 14, 'LREMOVEXATTR': 15, 'FREMOVEXATTR': 16}
for k, v in add_arm.items():
    if k not in arm_names:
        arm = arm.rstrip()[:-1] + f'\tSYS_{k} = {v}\n)\n'
        arm_names[k] = v
open('internal/linux/sysno_arm64.go', 'w', encoding='utf-8').write(arm)

lines = ['//go:build amd64', '', 'package linux', '', '// Syscall numbers (x86_64).', 'const (']
for v, n in x86:
    lines.append(f'\tSYS_{n.upper()} = {v}')
lines.append(')')
open('internal/linux/sysno_amd64.go', 'w', encoding='utf-8').write('\n'.join(lines) + '\n')

def names_file(tag, table):
    out = [f'//go:build windows && {tag}', '', 'package kernel', '', 'var sysNames = map[uint64]string{']
    seen = set()
    for v, n in sorted(table, key=lambda x: x[0]):
        if v in seen:
            continue
        seen.add(v)
        out.append(f'\t{v}: "{n}",')
    out.append('}')
    return '\n'.join(out) + '\n'

open('internal/kernel/sysnames_amd64.go', 'w', encoding='utf-8').write(names_file('amd64', x86))
open('internal/kernel/sysnames_arm64.go', 'w', encoding='utf-8').write(
    names_file('arm64', [(v, k.lower()) for k, v in arm_names.items()]))

# The common part of sysnames.go keeps only sysName().
open('internal/kernel/sysnames.go', 'w', encoding='utf-8').write('''//go:build windows

package kernel

func sysName(nr uint64) string {
	if s, ok := sysNames[nr]; ok {
		return s
	}
	return "syscall_" + itoa(int(nr))
}
''')

# fs.go used raw arm64 numbers for removexattr.
f = 'internal/kernel/fs.go'
t = open(f, encoding='utf-8').read()
t = t.replace('\tcase 14, 15, 16: // removexattr\n', '\tcase SYS_REMOVEXATTR, SYS_LREMOVEXATTR, SYS_FREMOVEXATTR:\n')
open(f, 'w', encoding='utf-8').write(t)
print('ok', len(x86), 'x86_64 syscalls')
