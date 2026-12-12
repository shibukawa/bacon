"""Checks the rules for changing user and group IDs.

Run as root in a container: python3 creds_test.py
"""
import ctypes, os, sys, threading

libc = ctypes.CDLL(None, use_errno=True)
failed = 0


def check(name, ok):
    global failed
    print("ok  " if ok else "FAIL", name, flush=True)
    failed += not ok


def refused(f, *a):
    try:
        f(*a)
    except PermissionError:
        return True
    return False


def child(f):
    """Runs f in a child, because dropped IDs do not come back."""
    sys.stdout.flush()
    pid = os.fork()
    if pid == 0:
        try:
            f()
        except BaseException as e:
            check(f"{f.__name__}: {e!r}", False)
        os._exit(failed != 0)
    if os.waitpid(pid, 0)[1]:
        global any_failed
        any_failed = True


any_failed = False


def dropped():
    os.setgroups([])
    os.setresgid(1000, 1000, 1000)
    os.setresuid(1000, 1000, 1000)
    for f, a in [(os.setuid, (0,)), (os.setgid, (0,)), (os.seteuid, (0,)), (os.setegid, (0,)),
                 (os.setreuid, (0, 0)), (os.setregid, (0, 0)), (os.setresuid, (0, 0, 0)),
                 (os.setresgid, (0, 0, 0)), (os.setresgid, (-1, -1, 0)), (os.setgroups, ([0],))]:
        check(f"dropped: {f.__name__}{a} is refused", refused(f, *a))
    libc.setfsuid(0)
    check("dropped: setfsuid(0) is refused", libc.setfsuid(-1) == 1000)
    check("dropped: IDs", os.getresuid() == os.getresgid() == (1000,) * 3)
    os.setresuid(1000, 1000, 1000)
    check("dropped: setting the same IDs", True)


def temporary():
    os.setegid(1000)
    os.seteuid(1000)
    check("temporary: file access", refused(open, "/etc/shadow"))
    check("temporary: setgroups is refused", refused(os.setgroups, []))
    os.seteuid(0)
    os.setegid(0)
    check("temporary: back to root", os.getresuid() == os.getresgid() == (0, 0, 0))


def threads():
    stop = threading.Event()
    ts = [threading.Thread(target=stop.wait) for _ in range(8)]
    [x.start() for x in ts]
    os.setgroups([5])
    os.setgid(1000)
    os.setuid(1000)
    check("threads: drop", os.getresuid() == os.getresgid() == (1000,) * 3)
    check("threads: root is refused", refused(os.setuid, 0))
    stop.set()


def execed():
    os.seteuid(1000)
    os.execv(sys.executable, [sys.executable, "-c",
             "import os, sys; sys.exit(os.getresuid() != (0, 1000, 1000))"])


for f in dropped, temporary, threads:
    child(f)
child(execed)
check("exec: saved ID follows the effective one", not any_failed)
sys.exit(any_failed or failed != 0)
