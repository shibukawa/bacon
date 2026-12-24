#!/bin/sh
# Assembles an Android root file system from the partitions' tars. APEXes are
# flattened: each is unpacked to a directory beside where it was, which apexd
# bind-mounts at /apex/NAME when ro.apex.updatable is false (there are no
# loop devices). /apex/NAME links to it, for programs run without init, and
# apex-info-list.xml lists them for linkerconfig; init hides both under the
# tmpfs it mounts on /apex.
set -e
apk add -q e2fsprogs-extra erofs-utils python3 tar >/dev/null
X="--xattrs --xattrs-include=security.selinux"
R=/root/rootfs; rm -rf $R; mkdir -p $R
# VENDOR and ODM may name the tars of other partitions (another device's,
# such as Cuttlefish's); BOOTCONFIG a file that becomes /bootconfig, the
# boot parameters bacon shows in /proc/bootconfig.
tar $X -xpf /in/system.tar -C $R
for p in system_ext product; do tar $X -xpf /in/$p.tar -C $R/$p; done
tar $X -xpf ${VENDOR:-/in/vendor.tar} -C $R/vendor
# On another device's vendor, the HALs that talk to its host (Cuttlefish's
# KeyMint, gatekeeper and oemlock, over /dev/hvc*) give way to the software
# ones of the image's own vendor (SDK_VENDOR: its tar). Its boot HAL goes
# too: there are no A/B slots (no misc partition), and vold waits for it.
if [ -n "$SDK_VENDOR" ]; then
  for f in bin/hw/android.hardware.security.keymint-service.rust bin/hw/android.hardware.gatekeeper-service.remote \
      bin/hw/android.hardware.oemlock-service.remote etc/init/android.hardware.security.keymint-service.rust.rc \
      etc/init/android.hardware.gatekeeper-service.remote.rc etc/init/android.hardware.oemlock-service.remote.rc \
      etc/vintf/manifest/android.hardware.security.keymint-service.rust.xml \
      etc/vintf/manifest/android.hardware.security.secureclock-service.rust.xml \
      etc/vintf/manifest/android.hardware.security.sharedsecret-service.rust.xml \
      etc/vintf/manifest/android.hardware.gatekeeper-service.remote.xml \
      etc/vintf/manifest/android.hardware.oemlock-service.remote.xml \
      etc/permissions/android.hardware.hardware_keystore.rust-keymint.xml \
      bin/hw/android.hardware.boot-service.default etc/init/android.hardware.boot-service.default.rc \
      etc/vintf/manifest/android.hardware.boot-service.default.xml; do
    rm -f $R/vendor/$f
  done
  tar $X -xpf $SDK_VENDOR -C $R/vendor ./bin/hw/android.hardware.security.keymint-service \
    ./bin/hw/android.hardware.gatekeeper@1.0-service.software ./etc/init/android.hardware.security.keymint-service.rc \
    ./etc/init/android.hardware.gatekeeper@1.0-service.software.rc \
    ./etc/vintf/manifest/android.hardware.security.keymint-service.xml \
    ./etc/vintf/manifest/android.hardware.security.secureclock-service.xml \
    ./etc/vintf/manifest/android.hardware.security.sharedsecret-service.xml \
    ./etc/vintf/manifest/android.hardware.gatekeeper@1.0-service.software.xml
  # Its 64-bit audio HAL in place of a 32-bit build of the same (bacon
  # runs no 32-bit code).
  tar $X -xpf $SDK_VENDOR -C $R/vendor ./bin/hw/android.hardware.audio.service
  # Their libraries: those of the image's vendor that the other has not.
  tar $X --skip-old-files -xpf $SDK_VENDOR -C $R/vendor ./lib64
  # The emulator's video decoders (c2.goldfish.*), which bacon serves on
  # the host's hardware (/dev/goldfish_address_space), with their codec
  # lists; and minigbm lets NV12 be scanned out, as Chrome asks for video.
  tar $X -xpf $SDK_VENDOR -C $R/vendor ./bin/hw/android.hardware.media.c2@1.0-service-goldfish \
    ./etc/init/android.hardware.media.c2@1.0-service-goldfish.rc \
    ./etc/vintf/manifest/android.hardware.media.c2@1.0-service-goldfish.xml \
    ./etc/seccomp_policy/android.hardware.media.c2@1.2-default-seccomp_policy \
    ./etc/media_codecs.xml ./etc/media_codecs_google_video.xml
  python3 /s/codecs.py $R/vendor/etc
  python3 /s/minigbm.py $R/vendor/lib64/libminigbm_gralloc.so
fi
if [ -n "$ODM" ]; then
  rm -rf $R/odm && mkdir $R/odm && tar $X -xpf $ODM -C $R/odm
fi
# No Wi-Fi and no Bluetooth: Cuttlefish's come from its host (a virtual
# wlan0 over cfg80211, Bluetooth over /dev/hvc5, nlinterceptor between
# wificond and the host), which bacon has none of. Without their HALs
# Android runs as a device whose Wi-Fi finds no chip (wificond no nl80211),
# instead of restarting them for ever. Wi-Fi stays a feature: Google's apps
# take WifiManager for granted. Bluetooth does not.
for f in bin/hw/android.hardware.bluetooth-service.default etc/init/bluetooth-service-default.rc \
    etc/vintf/manifest/bluetooth-service-default.xml etc/vintf/manifest/bluetooth_audio.xml \
    etc/permissions/android.hardware.bluetooth.xml etc/permissions/android.hardware.bluetooth_le.xml \
    bin/hw/android.hardware.net.nlinterceptor-service.default etc/init/nlinterceptor-default.rc \
    etc/vintf/manifest/nlinterceptor-default.xml \
    bin/hw/android.hardware.wifi-service bin/hw/hostapd bin/hw/wpa_supplicant bin/init.wifi bin/setup_wifi \
    etc/init/android.hardware.wifi-service.rc etc/init/hostapd.android.rc etc/init/init.wifi.sh.rc \
    etc/init/setup_wifi.rc etc/init/wpa_supplicant.rc etc/vintf/manifest/android.hardware.wifi-service.xml \
    etc/vintf/manifest/android.hardware.wifi.hostapd.xml etc/vintf/manifest/android.hardware.wifi.supplicant.xml \
    etc/permissions/android.hardware.wifi.direct.xml \
    etc/permissions/android.hardware.wifi.passpoint.xml bin/bt_vhci_forwarder etc/init/bt_vhci_forwarder.rc; do
  rm -f $R/vendor/$f
done
# Cuttlefish's x86_64 vendor has its Bluetooth HAL and features in an APEX.
rm -f $R/vendor/apex/com.google.cf.bt.apex
# Cuttlefish relabels /vendor at boot, which a device's read-only vendor
# shrugs off; here it would give the flattened APEXes in /vendor/apex the
# label of the rest of vendor, and init would start none of their HALs.
for f in $R/vendor/etc/init/*.rc; do sed -i '/^ *restorecon_recursive \/vendor$/d' $f; done
if [ -n "$BOOTCONFIG" ]; then cp $BOOTCONFIG $R/bootconfig; fi
# There are no block devices: /data is a tmpfs that mount_all mounts
# (androidboot.fstab_suffix=bacon), unencrypted, which lets zygote start.
printf '%s\n' 'tmpfs /data tmpfs nodev,noatime,nosuid,mode=0771,uid=1000,gid=1000 latemount' > $R/vendor/etc/fstab.bacon
mkdir -p /w; : > /w.list
for a in $(find $R/system/apex $R/system_ext/apex $R/product/apex $R/vendor/apex -name '*.apex' 2>/dev/null); do
  rm -rf /w/*; (cd /w && unzip -q -o $a apex_payload.img apex_manifest.pb original_apex 2>/dev/null || true)
  # A compressed APEX holds the APEX itself as original_apex.
  if [ -f /w/original_apex ]; then (cd /w && unzip -q -o original_apex apex_payload.img); fi
  set -- $(python3 /s/pbname.py /w/apex_manifest.pb); name=$1; ver=$2
  # The link is absolute, to where it is in the image: -e would follow it here.
  if [ -L $R/apex/$name ]; then echo "dup $name ($a)"; rm $a; continue; fi
  dir=$(dirname $a)/$name
  mkdir -p $dir
  magic=$(dd if=/w/apex_payload.img bs=1 skip=1024 count=4 2>/dev/null | od -An -tx1 | tr -d ' ')
  if [ "$magic" = e2e1f5e0 ]; then
    # With their SELinux labels: those of an APEX's files are in the APEX
    # (its file_contexts labels them when it is built), not on the device.
    rmdir $dir; fsck.erofs --extract=$dir --xattrs /w/apex_payload.img >/dev/null
    fmt=erofs
  else
    debugfs -R "rdump / $dir" /w/apex_payload.img >/dev/null 2>&1
    python3 /s/labels.py /w/apex_payload.img $dir >/dev/null
    fmt=ext4
  fi
  [ -n "$(ls $dir)" ] || echo "EMPTY: $name"
  rm $a
  ln -s ${dir#$R} $R/apex/$name
  echo "$name <- $(basename $a) ($fmt)"
  rel=${dir#$R}; part=$(echo $rel | cut -d/ -f2 | tr a-z A-Z)
  echo "    <apex-info moduleName=\"$name\" modulePath=\"$rel\" preinstalledModulePath=\"$rel\" versionCode=\"$ver\" versionName=\"\" isFactory=\"true\" isActive=\"true\" lastUpdateMillis=\"0\" provideSharedApexLibs=\"false\" partition=\"$part\"/>" >> /w.list
done
# APEXes link the libraries they share to /apex/sharedlibs, which apexd
# makes of the shared libraries' APEX only when it mounts APEX files. The
# links go to that APEX where apexd mounts it flattened (the same layout).
find $R/system/apex $R/system_ext/apex $R/vendor/apex -type l 2>/dev/null | while read l; do
  t=$(readlink $l)
  case $t in /apex/sharedlibs/*) ;; *) continue ;; esac
  rest=${t#/apex/sharedlibs/}
  for d in $R/system/apex/* $R/system_ext/apex/* $R/vendor/apex/*; do
    if [ -e $d/$rest ]; then ln -sfn /apex/$(basename $d)/$rest $l; break; fi
  done
done
{ echo '<?xml version="1.0" encoding="utf-8"?>'; echo '<apex-info-list>'; cat /w.list; echo '</apex-info-list>'; } > $R/apex/apex-info-list.xml
sed -i 's/^ro.apex.updatable=true$/ro.apex.updatable=false/' $R/vendor/build.prop
# 64-bit only: bacon runs no 32-bit code (nor do Apple's CPUs 32-bit ARM). A
# vendor built for both (Cuttlefish's) would start 32-bit programs and
# zygote32. ABI is arm64-v8a or x86_64.
for f in $R/vendor/build.prop $R/odm/etc/build.prop; do
  [ -f $f ] && sed -i -e "s/^\(ro\.[a-z]*\.product\.cpu\.abilist\)=.*/\1=${ABI:-arm64-v8a}/" \
    -e '/^ro\.[a-z]*\.product\.cpu\.abilist32=/d' \
    -e 's/^ro.zygote=zygote64_32$/ro.zygote=zygote64/' $f
done
echo 'dalvik.vm.dex2oat64.enabled=true' >> $R/vendor/build.prop # not dex2oat32
# There is one mount namespace: zygote cannot hide other apps' data from
# an app (it would mount over /data/data for all).
printf '%s\n' persist.zygote.app_data_isolation=false persist.zygote.vol_data_isolation=false >> $R/product/etc/build.prop
# Another device's vendor has a fingerprint of its own: Android takes the
# difference from system's for a broken build and says so at every boot.
fp=$(sed -n 's/^ro.system.build.fingerprint=//p' $R/system/build.prop)
if [ -n "$fp" ]; then
  for f in $R/vendor/build.prop $R/odm/etc/build.prop; do
    [ -f $f ] && sed -i "s|^\(ro\.[a-z]*\.build\.fingerprint\)=.*|\1=$fp|" $f
  done
fi
# Bluetooth's features go with its HAL (above), wherever the vendor says them:
# handheld_core_hardware.xml, or an APEX of permissions (Cuttlefish x86_64).
grep -rlE '<feature name="android.hardware.bluetooth(_le)?" */>' $R/vendor 2>/dev/null | while read f; do
  sed -i -E '/<feature name="android.hardware.bluetooth(_le)?" *\/>/d' "$f"
done
tar $X --numeric-owner -cf /out/rootfs.tar -C $R .
