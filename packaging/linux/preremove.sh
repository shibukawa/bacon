#!/bin/sh
# Stops the bacon serve of every user, with its containers, before the
# program goes away. Not on upgrades: the old one runs on, and the next
# command of bacon replaces it once it has no containers.
case "$1" in
remove | 0) ;; # deb, rpm
*) exit 0 ;;
esac
bacon=/usr/bin/bacon

# var PID NAME prints NAME=VALUE of the environment of a process.
var() { tr '\0' '\n' <"/proc/$1/environ" 2>/dev/null | grep "^$2=" | head -n 1; }

for p in /proc/[0-9]*; do
	pid=${p#/proc/}
	[ "$(readlink "$p/exe" 2>/dev/null)" = "$bacon" ] || continue
	[ "$(tr '\0' '\n' <"$p/cmdline" 2>/dev/null | sed -n 2p)" = serve ] || continue
	user=$(stat -c %U "$p" 2>/dev/null) || continue
	# As its user: asked by a signal, it would come back as a service.
	set --
	for n in HOME BACON_HOME XDG_RUNTIME_DIR; do
		v=$(var "$pid" "$n")
		[ -z "$v" ] || set -- "$@" "$v"
	done
	runuser -u "$user" -- env "$@" "$bacon" serve stop >/dev/null 2>&1 || kill "$pid" 2>/dev/null
	i=0
	while [ -d "$p" ] && [ $i -lt 100 ]; do
		sleep 0.1
		i=$((i + 1))
	done
done
exit 0
