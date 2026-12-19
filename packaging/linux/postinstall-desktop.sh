#!/bin/sh
# Loads the AppArmor profile where AppArmor runs (deb only: the rpm has none).
profile=/etc/apparmor.d/bacon-desktop
if [ -f "$profile" ] && [ -f /etc/apparmor.d/abi/4.0 ] && aa-enabled --quiet 2>/dev/null; then
	apparmor_parser -r -T -W "$profile" || true
fi
exit 0
