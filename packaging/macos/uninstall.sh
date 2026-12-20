#!/bin/sh
# Removes what the installer of bacon put on this Mac. Images and containers
# in ~/Library/Application Support/bacon stay.
set -e
if [ "$(id -u)" != 0 ]; then
	exec sudo "$0" "$@"
fi
pkill -x bacon-desktop 2>/dev/null || true # the app, which would stop bacon serve as well
# What bacon set up for the user who runs this: bacon serve, which runs from
# here, the service and the name docker.
if [ -n "${SUDO_USER:-}" ] && [ -x /usr/local/bacon/bin/bacon ]; then
	for c in "serve stop" "service uninstall" "uninstall docker"; do
		# shellcheck disable=SC2086
		sudo -u "$SUDO_USER" -H /usr/local/bacon/bin/bacon $c >/dev/null 2>&1 || true
	done
fi
for l in /usr/local/bin/bacon /usr/local/bin/bacon-docker; do
	case "$(readlink "$l" 2>/dev/null)" in
	../bacon/*) rm -f "$l" ;;
	esac
done
rm -rf /usr/local/bacon /Applications/bacon.app
pkgutil --forget io.github.shibukawa.bacon >/dev/null 2>&1 || true
pkgutil --forget io.github.shibukawa.bacon.docker >/dev/null 2>&1 || true
pkgutil --forget io.github.shibukawa.bacon.app >/dev/null 2>&1 || true
echo "bacon is removed. Your images and containers are left in ~/Library/Application Support/bacon."
