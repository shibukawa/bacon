#!/bin/sh
# Ends the app of every user before the program goes away: it stops its bacon
# serve. Not on upgrades: the old one runs on.
case "$1" in
remove | 0) ;; # deb, rpm
*) exit 0 ;;
esac
for p in /proc/[0-9]*; do
	[ "$(readlink "$p/exe" 2>/dev/null)" = /usr/bin/bacon-desktop ] || continue
	kill "${p#/proc/}" 2>/dev/null
	i=0
	while [ -d "$p" ] && [ $i -lt 100 ]; do
		sleep 0.1
		i=$((i + 1))
	done
done
if [ -f /etc/apparmor.d/bacon-desktop ] && aa-enabled --quiet 2>/dev/null; then
	apparmor_parser -R /etc/apparmor.d/bacon-desktop 2>/dev/null
fi
exit 0
