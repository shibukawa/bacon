# Gives the files unpacked from an ext4 image the SELinux labels they have
# there, and their setuid, setgid and sticky bits (debugfs's rdump drops
# both: it changes the owner after the mode): labels.py IMAGE DIR. Needs to
# be root with CAP_SYS_ADMIN, to set security.selinux.
import os, subprocess, sys, tempfile
img, top = sys.argv[1], sys.argv[2]
paths = []
for root, dirs, files in os.walk(top):
    for n in dirs + files:
        rel = os.path.relpath(os.path.join(root, n), top)
        if not any(c in rel for c in ' "\\\n'):
            paths.append(rel)
paths.append('.')
with tempfile.NamedTemporaryFile('w', delete=False) as f:
    for p in paths:
        f.write('ea_get -V "/%s" security.selinux\n' % ('' if p == '.' else p))
        f.write('stat "/%s"\n' % ('' if p == '.' else p))
out = subprocess.run(['debugfs', '-f', f.name, img], capture_output=True, text=True).stdout
os.unlink(f.name)
cur, n, modes = None, 0, 0
for line in out.split('\n'):
    if line.startswith('debugfs: ea_get -V "/'):
        cur = line[len('debugfs: ea_get -V "/'):].rsplit('" security.selinux', 1)[0]
        continue
    if line.startswith('debugfs: stat "/'):
        cur = None
        at = line[len('debugfs: stat "/'):-1]
        continue
    if 'Mode:' in line and 'Type: regular' in line or 'Mode:' in line and 'Type: directory' in line:
        mode = int(line.split('Mode:')[1].split()[0], 8)
        if mode & 0o7000:
            os.chmod(os.path.join(top, at) if at else top, mode & 0o7777)
            modes += 1
        continue
    label = line.strip()
    if cur is None or not label.startswith('u:'):
        continue
    path = os.path.join(top, cur) if cur else top
    try:
        os.setxattr(path, 'security.selinux', label.encode() + b'\0', follow_symlinks=False)
        n += 1
    except OSError as e:
        print('labels: %s: %s' % (path, e), file=sys.stderr)
    cur = None
print('labels: %d of %d in %s, %d special modes' % (n, len(paths), img, modes))
