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

# For the user who removes it (through sudo, or pkexec: a graphical package
# manager), also undo what bacon set up, as the uninstallers of Windows and
# macOS do: bacon service, and the name docker (~/.local/bin/docker), would
# point at a program that is gone. Images and containers (in ~/.local/share/bacon) stay.
user=
if [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != root ]; then
	user=$SUDO_USER
elif [ -n "${PKEXEC_UID:-}" ] && [ "$PKEXEC_UID" != 0 ]; then
	user=$(id -nu "$PKEXEC_UID" 2>/dev/null) || user=
fi
if [ -z "$user" ] || [ ! -x "$bacon" ]; then
	exit 0
fi
uid=$(id -u "$user") || exit 0
home=$(getent passwd "$user" | cut -d: -f6)
# runuser and setpriv are util-linux's; minimal systems may have only sudo.
if command -v runuser >/dev/null 2>&1; then
	switch="runuser -u $user --"
elif command -v setpriv >/dev/null 2>&1; then
	switch="setpriv --reuid=$uid --regid=$(id -g "$user") --init-groups"
elif command -v sudo >/dev/null 2>&1; then
	switch="sudo -n -u $user --"
else
	exit 0
fi
for c in "service uninstall" "uninstall docker"; do
	# With what systemctl --user needs to reach their systemd.
	# shellcheck disable=SC2086
	$switch env -i HOME="$home" USER="$user" LOGNAME="$user" PATH=/usr/bin:/bin \
		XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" \
		"$bacon" $c >/dev/null 2>&1 || true
done
exit 0
