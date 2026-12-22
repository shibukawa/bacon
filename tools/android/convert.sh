#!/bin/sh
# Prototype: turns an SDK system image (sys-img zip) into a bacon image, until
# `bacon android pull` does it in Go. Needs python3 and unzip on the host and
# bacon on PATH (or BACON). Example:
#
#   curl -O https://dl.google.com/android/repository/sys-img/google_apis/arm64-v8a-34_r14.zip
#   tools/android/convert.sh arm64-v8a-34_r14.zip /tmp/work android:34-google_apis-arm64
#
# system.img is a GPT disk whose partition super holds system, system_ext and
# product (dynamic partitions, lp.py); vendor.img holds vendor. They are ext4
# and are unpacked by debugfs in an alpine container, then assembled with
# their APEXes by mkroot.sh.
set -e
zip=$1 work=$2 tag=$3
[ -n "$tag" ] || { echo "usage: $0 SYSIMG.zip WORKDIR TAG" >&2; exit 2; }
here=$(cd "$(dirname "$0")" && pwd)
bacon=${BACON:-bacon}
mkdir -p "$work/img" "$work/parts" "$work/tar" "$work/ctx"
unzip -q -o "$zip" '*/system.img' '*/vendor.img' -d "$work/img"
img=$(dirname "$(find "$work/img" -name system.img | head -1)")
python3 -I "$here/gpt.py" "$img/system.img" | while read -r name first last size fs; do
	[ "$name" = super ] && python3 -I "$here/lp.py" "$img/system.img" "$first" "$work/parts"
done
python3 -I "$here/gpt.py" "$img/vendor.img" | while read -r name first last size fs; do
	[ "$name" = vendor ] && dd if="$img/vendor.img" of="$work/parts/vendor.img" bs=512 skip="$first" count=$((last - first + 1)) 2>/dev/null
done
# Privileged: the files get their SELinux labels back (labels.py).
$bacon run --rm --privileged -v "$work/parts:/in:ro" -v "$here:/s:ro" -v "$work/tar:/out" alpine:3.20 sh -c '
apk add -q e2fsprogs-extra python3 tar >/dev/null
for p in system system_ext product vendor; do
	mkdir -p /x/$p && debugfs -R "rdump / /x/$p" /in/$p.img >/dev/null 2>&1
	python3 /s/labels.py /in/$p.img /x/$p
	tar --xattrs --xattrs-include=security.selinux --numeric-owner -cf /out/$p.tar -C /x/$p . && rm -rf /x/$p
done'
$bacon run --rm --privileged -v "$work/tar:/in:ro" -v "$here:/s:ro" -v "$work/tar:/out" alpine:3.20 sh /s/mkroot.sh
ln -f "$work/tar/rootfs.tar" "$work/ctx/rootfs.tar"
cat > "$work/ctx/Dockerfile" <<'D'
FROM scratch
ADD rootfs.tar /
ENV PATH=/product/bin:/apex/com.android.runtime/bin:/apex/com.android.art/bin:/system_ext/bin:/system/bin:/system/xbin:/odm/bin:/vendor/bin:/vendor/xbin \
    ANDROID_ROOT=/system ANDROID_DATA=/data ANDROID_ART_ROOT=/apex/com.android.art \
    ANDROID_I18N_ROOT=/apex/com.android.i18n ANDROID_TZDATA_ROOT=/apex/com.android.tzdata
CMD ["/system/bin/sh"]
D
$bacon build -t "$tag" "$work/ctx"
