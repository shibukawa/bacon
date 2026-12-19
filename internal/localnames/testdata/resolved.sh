#!/bin/sh
# Runs TestResolved with a systemd-resolved of its own: in mount and network
# namespaces, with a /run and an /etc that are gone afterwards. As root, with
# systemd 258 or newer:
#
#   go test -c -o localnames.test ./internal/localnames
#   sudo internal/localnames/testdata/resolved.sh ./localnames.test
set -eu
test=$(realpath "$1")
if [ -z "${BACON_TEST_RESOLVED:-}" ]; then
	export BACON_TEST_RESOLVED=1
	exec unshare --mount --net --propagation private "$0" "$test"
fi
over=$(mktemp -d)
mount -t tmpfs none "$over"
mkdir "$over/up" "$over/work"
mount -t overlay overlay -o "lowerdir=/etc,upperdir=$over/up,workdir=$over/work" /etc
mount -t tmpfs none /run
mkdir -p /run/systemd/resolve
chown systemd-resolve:systemd-resolve /run/systemd/resolve
rm -f /etc/resolv.conf
echo "nameserver 127.0.0.53" >/etc/resolv.conf
ip link set lo up
# Without any network systemd-resolved asks nobody.
ip link add test0 type dummy
ip addr add 192.0.2.1/24 dev test0
ip link set test0 up
ip route add default dev test0
"$test" -test.v -test.run 'TestResolved$' -test.timeout 60s
