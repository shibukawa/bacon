# Exercises inotify inside a container:
#   bacon run --rm -v %CD%\testdata\inotify:/t:ro python:3-slim python /t/inotify_test.py [DIR]
# DIR is an empty directory to work in, e.g. on a bind mount.
import ctypes, errno, os, select, shutil, struct, sys, tempfile

libc = ctypes.CDLL(None, use_errno=True)
NAMES = {1: "ACCESS", 2: "MODIFY", 4: "ATTRIB", 8: "CLOSE_WRITE", 0x10: "CLOSE_NOWRITE", 0x20: "OPEN",
         0x40: "MOVED_FROM", 0x80: "MOVED_TO", 0x100: "CREATE", 0x200: "DELETE", 0x400: "DELETE_SELF",
         0x800: "MOVE_SELF", 0x4000: "Q_OVERFLOW", 0x8000: "IGNORED"}
ALL = 0xfff
os.chdir(tempfile.mkdtemp(dir=sys.argv[1] if len(sys.argv) > 1 else None))
fd = libc.inotify_init1(os.O_NONBLOCK)
cookies = []

def watch(path, mask=ALL):
    wd = libc.inotify_add_watch(fd, path.encode(), ctypes.c_uint32(mask))
    return wd if wd >= 0 else -ctypes.get_errno()

def events():
    out = []
    cookies.clear()
    while select.select([fd], [], [], 0.3)[0]:
        b = os.read(fd, 65536)
        while b:
            wd, mask, cookie, n = struct.unpack("iIII", b[:16])
            name = b[16:16 + n].rstrip(b"\0").decode()
            b = b[16 + n:]
            if cookie: cookies.append(cookie)
            out.append("%d:%s%s%s" % (wd, NAMES[mask & 0xffff], "/" if mask & 0x40000000 else "", " " + name if name else ""))
    return out

failed = False
def check(what, want, got=None):
    global failed
    got = events() if got is None else got
    want = ([w for w in want.split(", ") if w] if isinstance(want, str) else want)
    ok = got == want
    failed |= not ok
    print("ok  " if ok else "FAIL", what, "" if ok else "\n  got  %s\n  want %s" % (got, want))

os.mkdir("d"); os.mkdir("e")
check("first watch", 1, watch("d"))
check("same watch", 1, watch("d"))
check("missing", -errno.ENOENT, watch("nope"))
check("no events", -errno.EINVAL, watch("d", 0))
open("d/plain", "w").close() ; events()
check("not a directory", -errno.ENOTDIR, watch("d/plain", ALL | 0x1000000))
os.unlink("d/plain"); events()

with open("d/f", "w") as f: f.write("x")
check("create and write", "1:CREATE f, 1:OPEN f, 1:MODIFY f, 1:CLOSE_WRITE f")
with open("d/f") as f: f.read()
check("read", "1:OPEN f, 1:ACCESS f, 1:CLOSE_NOWRITE f")
with open("d/f", "w") as f: pass
check("truncate on open", "1:MODIFY f, 1:OPEN f, 1:CLOSE_WRITE f")
os.truncate("d/f", 10); check("truncate", "1:MODIFY f")
os.chmod("d/f", 0o600); check("chmod", "1:ATTRIB f")
os.utime("d/f"); check("utime", "1:ATTRIB f")
os.mkdir("d/sub"); check("mkdir", "1:CREATE/ sub")
os.rmdir("d/sub"); check("rmdir", "1:DELETE/ sub")
os.rename("d/f", "d/g"); check("rename", "1:MOVED_FROM f, 1:MOVED_TO g")
os.symlink("g", "d/l"); check("symlink", "1:CREATE l")
with open("d/l") as f: pass
check("through a symlink", "1:OPEN g, 1:CLOSE_NOWRITE g")
os.unlink("d/l"); events()

check("second directory", 2, watch("e"))
os.rename("d/g", "e/g"); check("move", "1:MOVED_FROM g, 2:MOVED_TO g")
os.rename("e/g", "e/h"); events()
os.rename("e/h", "e/g"); got = events(); check("cookies", True, len(cookies) == 2 and cookies[0] == cookies[1])
check("file watch", 3, watch("e/g"))
f = open("e/g", "a"); f.write("y"); f.close()
check("both watches", ["2:OPEN g", "3:OPEN", "2:MODIFY g", "3:MODIFY", "2:CLOSE_WRITE g", "3:CLOSE_WRITE"])
os.rename("e/g", "e/k"); check("move self", "2:MOVED_FROM g, 2:MOVED_TO k, 3:MOVE_SELF")
os.unlink("e/k"); check("delete self", "2:DELETE k, 3:ATTRIB, 3:DELETE_SELF, 3:IGNORED")
check("remove watch", 0, libc.inotify_rm_watch(fd, 2)); check("ignored", "2:IGNORED")
check("remove it again", -1, libc.inotify_rm_watch(fd, 2))
watch("e", 0x100 | 0x80000000)
open("e/1", "w").close(); open("e/2", "w").close()
check("one shot", "4:CREATE 1, 4:IGNORED")
watch("d", 0x200)
open("d/x", "w").close(); os.unlink("d/x"); check("mask replaced", "1:DELETE x")
watch("d", 0x100 | 0x20000000)
open("d/x", "w").close(); os.unlink("d/x"); check("mask added", "1:CREATE x, 1:DELETE x")
shutil.rmtree("d"); check("directory gone", "1:IGNORED")
watch("e", 0x100)
for i in range(17000): os.mkdir("e/d%d" % i)
got = events(); check("overflow", True, len(got) == 16384 and got[-1] == "-1:Q_OVERFLOW")
try: os.read(fd, 1)
except BlockingIOError: check("empty", True, True)
os.mkdir("e/last")
try: os.read(fd, 8); check("short buffer", True, False)
except OSError as e: check("short buffer", errno.EINVAL, e.errno)
d = os.getcwd(); os.chdir("/"); shutil.rmtree(d)
sys.exit(failed)
