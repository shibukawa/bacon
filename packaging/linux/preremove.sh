#!/bin/sh
# Before bacon is removed (not upgraded): undoes what bacon set up for the
# user who removes it, as the uninstallers of Windows and macOS do. bacon serve
# runs from /usr/bin/bacon and would go on running the removed program, with
# its containers; bacon service and the name docker (~/.local/bin/docker)
# would point at a program that is gone. Images and containers in ~/.bacon
# stay. Other users' bacon serve go on until they end.
case "$1" in
remove) ;; # deb: prerm remove (upgrade NEW-VERSION on upgrades)
0) ;;      # rpm: %preun on erase (1 on upgrades)
*) exit 0 ;;
esac

# The user who asked: through sudo, or pkexec (a graphical package manager).
user=
if [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != root ]; then
	user=$SUDO_USER
elif [ -n "${PKEXEC_UID:-}" ] && [ "$PKEXEC_UID" != 0 ]; then
	user=$(id -nu "$PKEXEC_UID" 2>/dev/null) || user=
fi
if [ -z "$user" ] || [ ! -x /usr/bin/bacon ]; then
	exit 0
fi
uid=$(id -u "$user") || exit 0
home=$(getent passwd "$user" | cut -d: -f6)

# As that user (runuser and setpriv are util-linux's; minimal systems may have
# only sudo), with what systemctl --user needs to reach their systemd.
if command -v runuser >/dev/null 2>&1; then
	switch="runuser -u $user --"
elif command -v setpriv >/dev/null 2>&1; then
	switch="setpriv --reuid=$uid --regid=$(id -g "$user") --init-groups"
elif command -v sudo >/dev/null 2>&1; then
	switch="sudo -n -u $user --"
else
	exit 0
fi
as_user() {
	# shellcheck disable=SC2086
	$switch env -i HOME="$home" USER="$user" LOGNAME="$user" PATH=/usr/bin:/bin \
		XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" "$@"
}
for c in "serve stop" "service uninstall" "uninstall docker"; do
	# shellcheck disable=SC2086
	as_user /usr/bin/bacon $c >/dev/null 2>&1 || true
done
exit 0
