#!/bin/bash
# Checks capabilities, set-user-ID programs, chown and kill with the tools of
# a Debian image. Run as root in a container: bash caps_test.sh
# It installs sudo, libcap2-bin and gcc.
apt-get update -qq >/dev/null && apt-get install -y -qq sudo libcap2-bin gcc libc6-dev >/dev/null 2>&1
failed=0
check() { # name, expected, command...
	local name=$1 want=$2 got
	shift 2
	got=$("$@" 2>&1)
	if [[ "$got" == $want ]]; then echo "ok   $name"; else echo "FAIL $name: $got"; failed=1; fi
}
useradd -m bob; echo bob:secret | chpasswd; echo 'bob ALL=(ALL) NOPASSWD:ALL' >/etc/sudoers.d/bob
bob() { setpriv --reuid=bob --regid=bob --init-groups "$@"; }
status() { grep -E "^$1:" /proc/self/status | cut -f2; }
cat >/tmp/ids.c <<'C'
#define _GNU_SOURCE
#include <stdio.h>
#include <sys/auxv.h>
#include <unistd.h>
int main() {
	uid_t r, e, s;
	getresuid(&r, &e, &s);
	printf("%d %d %d secure=%lu read=%d real=%d\n", r, e, s, getauxval(AT_SECURE),
	       fopen("/etc/shadow", "r") != 0, access("/etc/shadow", R_OK));
}
C
gcc -o /usr/local/bin/ids /tmp/ids.c; cp /usr/local/bin/ids /usr/local/bin/suid; chmod 4755 /usr/local/bin/suid
B=$(id -u bob)

check "root has Docker's capabilities" "0000000080000000|00000000a80425fb" bash -c 'echo "0000000080000000|$(grep CapEff /proc/self/status | cut -f2)"'
check "setpriv drops all" "uid=$B(bob) gid=$B(bob) groups=$B(bob)" bob id
check "user has no capabilities" "0000000000000000" bob awk '/CapEff/{print $2}' /proc/self/status
check "groups in /proc" "5 7 " setpriv --groups=5,7 sed -n 's/^Groups:\t//p' /proc/self/status
check "plain program" "$B $B $B secure=0 read=0 real=-1" bob ids
check "set-user-ID program" "$B 0 0 secure=1 read=1 real=-1" bob suid
check "no new privileges" "$B $B $B secure=0 read=0 real=-1" bob setpriv --no-new-privs suid
check "sudo" "0" bob sudo id -u
check "su with a password" "0" bob bash -c 'echo root:secret | sudo chpasswd; echo secret | su -c "id -u" 2>/dev/null'
check "su with a wrong password" "*Authentication failure*" bob bash -c 'echo wrong | su -c "id -u"'
check "passwd database is safe" "*Permission denied*" bob bash -c 'echo x >>/etc/shadow'

cp /usr/bin/id /tmp/copy; chmod 4755 /tmp/copy; chown bob /tmp/copy
check "chown clears set-user-ID" "755" stat -c %a /tmp/copy
chmod 4777 /tmp/copy
check "a write clears set-user-ID" "777" bob bash -c 'echo x >>/tmp/copy; stat -c %a /tmp/copy'
touch /tmp/rootfile
check "chgrp of another's file" "*not permitted*" bob chgrp bob /tmp/rootfile
check "chown to another user" "*not permitted*" bob bash -c 'touch /tmp/b; chown root /tmp/b'
check "chgrp to another group" "*not permitted*" bob chgrp daemon /tmp/b
check "root chown" "" chown daemon:daemon /tmp/b

sleep 60 & S=$!
check "kill another's process" "*not permitted*" bob bash -c "kill $S"
check "kill -0 another's process" "*not permitted*" bob bash -c "kill -0 $S"
check "root kills" "" kill $S
check "user kills own process" "143" bob bash -c 'sleep 60 & kill $!; wait $!; echo $?'

cp /usr/local/bin/ids /usr/local/bin/fcap
check "setcap" "" setcap cap_dac_read_search,cap_dac_override+ep /usr/local/bin/fcap
check "setcap by a user" "denied" bob bash -c "/sbin/setcap cap_chown+ep /tmp/b 2>/dev/null || echo denied"
check "file capability outside the bounding set" "*not permitted*" bob fcap
setcap cap_dac_override+ep /usr/local/bin/fcap
check "getcap" "/usr/local/bin/fcap cap_dac_override=ep" getcap /usr/local/bin/fcap
# access() ignores the capabilities of a real user other than root.
check "file capability" "$B $B $B secure=1 read=1 real=-1" bob fcap
check "ambient capability" "$B $B $B secure=0 read=1 real=-1" setpriv --reuid=bob --regid=bob --clear-groups --inh-caps=+dac_override --ambient-caps=+dac_override ids
check "bounding set" "0 0 0 secure=0 read=* real=*" setpriv --bounding-set=-all ids
check "chroot by a user" "*not permitted*" bob /usr/sbin/chroot / true
check "mknod by a user" "*not permitted*" bob mknod /tmp/n c 1 3
check "capsh" "*Current:*cap_chown*" capsh --print

# Files and directories.
mkdir -m 700 /shut; echo secret >/shut/f; chmod 644 /shut/f; cp /usr/bin/id /shut/id
mkdir /d; echo x >/d/x; echo y >/tmp/theirs
check "read below a closed directory" "*Permission denied*" bob cat /shut/f
check "stat below a closed directory" "*Permission denied*" bob stat /shut/f
check "execute below a closed directory" "*Permission denied*" bob bash -c /shut/id
check "relative to a closed directory" "*Permission denied*" bash -c 'cd /shut; setpriv --reuid=bob --regid=bob --init-groups cat f'
check "root reads it" "secret" cat /shut/f
check "rename" "*Permission denied*" bob mv -f /d/x /d/y
check "rename into" "*Permission denied*" bob bash -c 'touch /tmp/m; mv -f /tmp/m /d/m'
check "replace in /tmp" "*not permitted*" bob bash -c 'mv -f /tmp/m /tmp/theirs'
check "delete from /tmp" "*not permitted*" bob rm -f /tmp/theirs
check "symlink" "*Permission denied*" bob ln -s a /d/l
check "link" "*Permission denied*" bob ln /d/x /d/l
check "fifo" "*Permission denied*" bob mkfifo /d/p
check "truncate" "*Permission denied*" bob perl -e 'truncate("/etc/passwd", 0) or print $!'
check "set times" "*not permitted*" bob touch -c -d 2001-01-01 /etc/passwd
check "touch" "*Permission denied*" bob touch -c /etc/passwd
check "own files" "b" bob bash -c 'cd ~bob; mkdir a; echo b >a/f; mv a/f g; ln g h; ln -s h i; touch -d 2001-01-01 g; mv a c; rmdir c; cat i'
check "environment of root" "*Permission denied*" bob cat /proc/1/environ
check "files of root" "*Permission denied*" bob ls /proc/1/fd
check "program of root" "*Permission denied*" bob readlink -v /proc/1/exe
check "own /proc" "ok" bob bash -c 'cat /proc/self/environ >/dev/null && ls /proc/self/fd >/dev/null && readlink /proc/self/exe >/dev/null && echo ok >/proc/self/fd/1'
cat >/tmp/sock.pl <<'P'
use Socket; my ($op, $path) = @ARGV;
socket(my $s, PF_UNIX, SOCK_STREAM, 0); my $a = sockaddr_un($path);
($op eq "bind" ? bind($s, $a) && listen($s, 5) : connect($s, $a)) or print "$!";
sleep 5 if $op eq "bind";
P
check "bind a socket" "Permission denied" bob perl /tmp/sock.pl bind /d/s
perl /tmp/sock.pl bind /tmp/s & sleep 1
check "connect to a socket" "Permission denied" bob perl /tmp/sock.pl connect /tmp/s
chmod 777 /tmp/s
check "connect to an open socket" "" bob perl /tmp/sock.pl connect /tmp/s
exit $failed
