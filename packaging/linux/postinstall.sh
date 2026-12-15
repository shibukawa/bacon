#!/bin/sh
# Says, once, what bacon needs to use KVM. It changes nothing.
case "$1" in
configure) [ -z "$2" ] || exit 0 ;; # deb: not on upgrades
1) ;;                               # rpm: the first installation
*) exit 0 ;;
esac
if [ -e /dev/kvm ]; then
	echo "bacon runs containers on KVM when your user can open /dev/kvm. On most"
	echo "systems that takes the group kvm: sudo usermod -aG kvm \$USER, then log in again."
	echo "Without it, bacon runs them in traced processes (slower)."
fi
exit 0
