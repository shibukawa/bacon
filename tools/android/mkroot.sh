#!/bin/sh
# Assembles an Android root file system from the partitions' tars: APEXes
# unpacked to /apex/NAME (the name from apex_manifest.pb), as apexd would mount them.
set -e
apk add -q e2fsprogs-extra erofs-utils python3 >/dev/null
R=/root/rootfs; rm -rf $R; mkdir -p $R
tar -xpf /in/system.tar -C $R
for p in system_ext product vendor; do tar -xpf /in/$p.tar -C $R/$p; done
mkdir -p /w; : > /w.list
for a in $(find $R/system/apex $R/system_ext/apex $R/product/apex $R/vendor/apex -name '*.apex' 2>/dev/null); do
  rm -rf /w/*; (cd /w && unzip -q -o $a apex_payload.img apex_manifest.pb original_apex 2>/dev/null || true)
  # A compressed APEX holds the APEX itself as original_apex.
  if [ -f /w/original_apex ]; then (cd /w && unzip -q -o original_apex apex_payload.img); fi
  set -- $(python3 /s/pbname.py /w/apex_manifest.pb); name=$1; ver=$2
  if [ -d $R/apex/$name ] && [ -n "$(ls $R/apex/$name)" ]; then echo "dup $name ($a)"; continue; fi
  mkdir -p $R/apex/$name
  magic=$(dd if=/w/apex_payload.img bs=1 skip=1024 count=4 2>/dev/null | od -An -tx1 | tr -d ' ')
  if [ "$magic" = e2e1f5e0 ]; then
    rmdir $R/apex/$name; fsck.erofs --extract=$R/apex/$name /w/apex_payload.img >/dev/null
    fmt=erofs
  else
    debugfs -R "rdump / $R/apex/$name" /w/apex_payload.img >/dev/null 2>&1
    fmt=ext4
  fi
  [ -n "$(ls $R/apex/$name)" ] || echo "EMPTY: $name"
  echo "$name <- $(basename $a) ($fmt)"
  rel=${a#$R}; part=$(echo $rel | cut -d/ -f2 | tr a-z A-Z)
  echo "    <apex-info moduleName=\"$name\" modulePath=\"$rel\" preinstalledModulePath=\"$rel\" versionCode=\"$ver\" versionName=\"\" isFactory=\"true\" isActive=\"true\" lastUpdateMillis=\"0\" provideSharedApexLibs=\"false\" partition=\"$part\"/>" >> /w.list
done
{ echo '<?xml version="1.0" encoding="utf-8"?>'; echo '<apex-info-list>'; cat /w.list; echo '</apex-info-list>'; } > $R/apex/apex-info-list.xml
tar --numeric-owner -cf /out/rootfs.tar -C $R .
