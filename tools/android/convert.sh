#!/bin/sh
# Prototype: turns an SDK system image (sys-img zip) into a bacon image, until
# `bacon android pull` does it in Go. Needs python3 and unzip on the host and
# bacon on PATH (or BACON). Example:
#
#   curl -O https://dl.google.com/android/repository/sys-img/google_apis/arm64-v8a-34_r14.zip
#   curl -O https://ci.android.com/builds/submitted/17174556/aosp_cf_arm64_phone-userdebug/latest/raw/aosp_cf_arm64_phone-img-17174556.zip
#   tools/android/convert.sh arm64-v8a-34_r14.zip /tmp/work android:34-hybrid-arm64 \
#     aosp_cf_arm64_phone-img-17174556.zip
#
# On x86_64 hosts, the x86_64 images of the same builds:
#
#   curl -O https://dl.google.com/android/repository/sys-img/google_apis/x86_64-34_r14.zip
#   curl -O https://ci.android.com/builds/submitted/17174556/aosp_cf_x86_64_phone-userdebug/latest/raw/aosp_cf_x86_64_phone-img-17174556.zip
#   tools/android/convert.sh x86_64-34_r14.zip /tmp/work android:34-hybrid-x86_64 \
#     aosp_cf_x86_64_phone-img-17174556.zip
#
# The ABI is the SDK image's (ABI=arm64-v8a or x86_64 says otherwise).
#
# system.img is a GPT disk whose partition super holds system, system_ext and
# product (dynamic partitions, lp.py); vendor.img holds vendor. They are ext4
# and are unpacked by debugfs in an alpine container, then assembled with
# their APEXes by mkroot.sh.
#
# With a Cuttlefish image (CF.zip, from ci.android.com), its vendor and odm
# take the place of the SDK's, whose graphics need the emulator's goldfish
# devices: Cuttlefish's run in the guest. They come from its sparse
# super.img (EROFS), its boot parameters from vendor_boot.img.
set -e
zip=$1 work=$2 tag=$3 cf=$4
[ -n "$tag" ] || { echo "usage: $0 SYSIMG.zip WORKDIR TAG [CF.zip]" >&2; exit 2; }
here=$(cd "$(dirname "$0")" && pwd)
bacon=${BACON:-bacon}
case ${ABI:-$(basename "$zip")} in
*x86_64*) abi=x86_64 ;;
*) abi=arm64-v8a ;;
esac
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
$bacon run --rm --privileged -v "$work/parts:/in:ro" -v "$here:/s:ro" -v "$work/tar:/out" alpine:3.21 sh -c '
apk add -q e2fsprogs-extra python3 tar >/dev/null
for p in system system_ext product vendor; do
	mkdir -p /x/$p && debugfs -R "rdump / /x/$p" /in/$p.img >/dev/null 2>&1
	python3 /s/labels.py /in/$p.img /x/$p
	tar --xattrs --xattrs-include=security.selinux --numeric-owner -cf /out/$p.tar -C /x/$p . && rm -rf /x/$p
done'
env=
if [ -n "$cf" ]; then
	mkdir -p "$work/cf/parts"
	unzip -q -o "$cf" super.img vendor_boot.img -d "$work/cf"
	python3 -I "$here/simg2img.py" "$work/cf/super.img" "$work/cf/super.raw"
	python3 -I "$here/lp.py" "$work/cf/super.raw" 0 "$work/cf/parts"
	rm -f "$work/cf/super.img" "$work/cf/super.raw"
	$bacon run --rm --privileged -v "$work/cf/parts:/in:ro" -v "$work/tar:/out" alpine:3.21 sh -c '
apk add -q erofs-utils tar >/dev/null
for p in vendor odm; do
	mkdir -p /x/$p && fsck.erofs --extract=/x/$p --xattrs /in/${p}_a.img >/dev/null
	tar --xattrs --xattrs-include=security.selinux --numeric-owner -cf /out/cf-$p.tar -C /x/$p . && rm -rf /x/$p
done'
	rm -rf "$work/cf/parts"
	# Its boot parameters, without A/B slots (no misc partition), and those
	# that Cuttlefish's launcher adds for graphics in the guest (ANGLE on
	# SwiftShader, minigbm, the composer on DRM), with the fstab of
	# mkroot.sh (/data on tmpfs).
	python3 -I "$here/vendorboot.py" "$work/cf/vendor_boot.img" "$work/cf"
	{
		tr '\0' '\n' < "$work/cf/bootconfig" | grep -v -e '^$' -e slot_suffix -e fstab_suffix
		printf '%s\n' androidboot.fstab_suffix=bacon androidboot.lcd_density=320 \
			androidboot.hardware.egl=angle androidboot.hardware.vulkan=pastel \
			androidboot.hardware.gralloc=minigbm androidboot.hardware.hwcomposer=ranchu \
			androidboot.hardware.hwcomposer.mode=client androidboot.hardware.hwcomposer.display_finder_mode=drm \
			androidboot.cpuvulkan.version=4202496 androidboot.opengles.version=196609 \
			androidboot.serialno=BACON0001 androidboot.verifiedbootstate=orange
	} > "$work/tar/cf-bootconfig"
	env="-e ABI=$abi -e VENDOR=/in/cf-vendor.tar -e ODM=/in/cf-odm.tar -e BOOTCONFIG=/in/cf-bootconfig -e SDK_VENDOR=/in/vendor.tar"
fi
[ -n "$env" ] || env="-e ABI=$abi"
$bacon run --rm --privileged $env -v "$work/tar:/in:ro" -v "$here:/s:ro" -v "$work/tar:/out" alpine:3.21 sh /s/mkroot.sh
ln -f "$work/tar/rootfs.tar" "$work/ctx/rootfs.tar"
# Mesa's Venus for Cuttlefish's graphics, from bacon-contrib (mesa-android):
# Vulkan on the host's GPU, which bacon chooses for containers with the GPU
# (ro.hardware.vulkan=virtio; SwiftShader stays for the others). A release
# and the SHA-256 of its file for each ABI; VENUS_TAR=FILE takes a file of
# one's own (mesa-android/build.sh VERSION ARCH) instead.
case $abi in
arm64-v8a)
	varch=arm64
	venus=mesa-android-26.3.3-9cb7e84710075d48
	venus_sha256=72946e33432c7c2f7800a82f2705f5614859683c8bc98e5c07f2956fa69bbd10
	;;
x86_64)
	varch=x86_64
	venus= # not released yet
	venus_sha256=
	;;
esac
rm -f "$work/ctx/vulkan.virtio.so" "$work/venus.tar.gz"
if [ -n "$cf" ]; then
	if [ -n "${VENUS_TAR:-}" ]; then
		cp "$VENUS_TAR" "$work/venus.tar.gz"
	elif [ -n "$venus" ]; then
		curl -fsSL --retry 3 -o "$work/venus.tar.gz" "https://github.com/shibukawa/bacon-contrib/releases/download/$venus/$venus-$varch.tar.gz"
		echo "$venus_sha256  $work/venus.tar.gz" | shasum -a 256 -c - >/dev/null
	else
		echo "convert.sh: no Venus for $abi: the image has SwiftShader only" >&2
	fi
fi
if [ -f "$work/venus.tar.gz" ] && [ -n "$cf" ]; then
	rm -rf "$work/venus" && mkdir -p "$work/venus"
	tar -xzf "$work/venus.tar.gz" -C "$work/venus"
	so=$(find "$work/venus" -path '*/hw/vulkan.virtio.so' | head -1)
	[ -n "$so" ] || { echo "convert.sh: no hw/vulkan.virtio.so in the Venus archive" >&2; exit 1; }
	cp "$so" "$work/ctx/vulkan.virtio.so"
	rm -f "$work/venus.tar.gz"
fi
cat > "$work/ctx/Dockerfile" <<'D'
FROM scratch
ADD rootfs.tar /
ENV PATH=/product/bin:/apex/com.android.runtime/bin:/apex/com.android.art/bin:/system_ext/bin:/system/bin:/system/xbin:/odm/bin:/vendor/bin:/vendor/xbin \
    ANDROID_ROOT=/system ANDROID_DATA=/data ANDROID_ART_ROOT=/apex/com.android.art \
    ANDROID_I18N_ROOT=/apex/com.android.i18n ANDROID_TZDATA_ROOT=/apex/com.android.tzdata
CMD ["/system/bin/sh"]
D
if [ -f "$work/ctx/vulkan.virtio.so" ]; then
	echo 'COPY vulkan.virtio.so /vendor/lib64/hw/vulkan.virtio.so' >> "$work/ctx/Dockerfile"
fi
$bacon build -t "$tag" "$work/ctx"
