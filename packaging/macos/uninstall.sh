#!/bin/sh
# Removes what the installer of bacon put on this Mac. Images and containers
# in ~/.bacon stay.
set -e
if [ "$(id -u)" != 0 ]; then
	exec sudo "$0" "$@"
fi
for l in /usr/local/bin/bacon /usr/local/bin/bacon-docker; do
	case "$(readlink "$l" 2>/dev/null)" in
	../bacon/*) rm -f "$l" ;;
	esac
done
rm -rf /usr/local/bacon
pkgutil --forget io.github.shibukawa.bacon >/dev/null 2>&1 || true
pkgutil --forget io.github.shibukawa.bacon.docker >/dev/null 2>&1 || true
echo "bacon is removed. ~/.bacon is left; so is the name docker in ~/.local/bin if the settings made it."
