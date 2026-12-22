# Gives the files unpacked from an ext4 image the SELinux labels they have
# there (debugfs's rdump drops them): labels.py IMAGE DIR. Needs to be
# root with CAP_SYS_ADMIN, to set security.selinux.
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
out = subprocess.run(['debugfs', '-f', f.name, img], capture_output=True, text=True).stdout
os.unlink(f.name)
cur, n = None, 0
for line in out.split('\n'):
    if line.startswith('debugfs: ea_get -V "/'):
        cur = line[len('debugfs: ea_get -V "/'):].rsplit('" security.selinux', 1)[0]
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
print('labels: %d of %d in %s' % (n, len(paths), img))
