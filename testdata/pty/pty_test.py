# Exercises pseudo-terminals inside a container:
#   bacon run --rm -v %CD%\testdata\pty:/t:ro python:3-slim python /t/pty_test.py
import errno, fcntl, os, pty, select, signal, struct, subprocess, sys, termios, time, tty

def check(name, ok, info=""):
    print("ok  " if ok else "FAIL", name, info)
    if not ok:
        check.failed = True
check.failed = False

def drain(fd, t=5):
    out = b""
    end = time.time() + t
    while time.time() < end:
        if not select.select([fd], [], [], 0.5)[0]:
            continue
        try:
            b = os.read(fd, 65536)
        except OSError as e:
            return out, e.errno
        if not b:
            return out, 0
        out += b
    return out, "timeout"

m, s = pty.openpty()
name = os.ttyname(s)
check("ttyname", name in ["/dev/pts/" + x for x in os.listdir("/dev/pts")], name)
check("isatty", os.isatty(s) and os.isatty(m))
m2, s2 = pty.openpty()
check("numbers differ", os.ttyname(s2) != name)
os.close(m2); os.close(s2)
check("node removed", sorted(os.listdir("/dev/pts")) == sorted([os.path.basename(name), "ptmx"]), os.listdir("/dev/pts"))
fcntl.ioctl(m, termios.TIOCSWINSZ, struct.pack("4H", 33, 99, 0, 0))
check("window size", os.get_terminal_size(s) == (99, 33))
os.write(m, b"line\n")
check("canonical read", os.read(s, 100) == b"line\n")
check("echo", os.read(m, 100) == b"line\r\n")
tty.setraw(s)
os.write(m, b"\x03\r")
check("raw read", os.read(s, 100) == b"\x03\r")
os.close(s)
check("EIO after close", drain(m)[1] == errno.EIO)
os.close(m)

# A session with a controlling terminal.
pid, fd = pty.fork()
if pid == 0:
    t = os.open("/dev/tty", os.O_RDWR)
    os.write(t, b"tty %d %d\n" % (os.tcgetpgrp(0) == os.getpid(), os.getsid(0) == os.getpid()))
    os.execvp("sh", ["sh", "-c", "trap 'echo got winch' WINCH; echo ready; sleep 1; trap 'echo got int; exit 7' INT; echo again; while :; do sleep 0.1; done"])
out = b""
while b"ready" not in out: out += os.read(fd, 1000)
check("/dev/tty", b"tty 1 1" in out, out)
fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("4H", 40, 100, 0, 0))
while b"again" not in out: out += os.read(fd, 1000)
check("SIGWINCH", b"got winch" in out, out)
os.write(fd, b"\x03")
rest, e = drain(fd)
check("^C", b"got int" in rest and os.waitstatus_to_exitcode(os.waitpid(pid, 0)[1]) == 7, rest)
os.close(fd)

# Closing the master hangs up the session.
pid, fd = pty.fork()
if pid == 0:
    os.execvp("sleep", ["sleep", "100"])
time.sleep(0.5)
os.close(fd)
check("SIGHUP", os.WTERMSIG(os.waitpid(pid, 0)[1]) == signal.SIGHUP)

# More output than any buffer.
pid, fd = pty.fork()
if pid == 0:
    os.execvp("sh", ["sh", "-c", "head -c 3000000 /dev/zero | tr '\\0' x"])
out, e = drain(fd, 60)
check("bulk output", len(out) == 3000000 and e == errno.EIO, (len(out), e))
os.waitpid(pid, 0); os.close(fd)

# stdin handled by a program that reads to the end of file.
pid, fd = pty.fork()
if pid == 0:
    os.execvp("cat", ["cat"])
os.write(fd, b"hello\n\x04")
out, e = drain(fd)
check("cat until ^D", out == b"hello\r\nhello\r\n" and e == errno.EIO, (out, e))
os.waitpid(pid, 0); os.close(fd)

for i in range(200):
    a, b = pty.openpty(); os.close(a); os.close(b)
check("no leak", os.listdir("/dev/pts") == ["ptmx"], os.listdir("/dev/pts"))
sys.exit(check.failed)
