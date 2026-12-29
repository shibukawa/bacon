#!/bin/sh
# mkapk.sh DIR OUT.apk [AAR...]
#
# Builds a debug APK without Gradle, with the SDK's own tools: aapt2 links the
# manifest (and res/, if DIR has one), javac compiles DIR/src against
# android.jar and the AARs' classes, d8 makes the dex, the AARs' native
# libraries go to lib/, and apksigner signs it with the debug key.
#
# The SDK is $ANDROID_HOME (or $ANDROID_SDK_ROOT, or Homebrew's
# android-commandlinetools); the newest build-tools and platform are used.
set -eu

if [ $# -lt 2 ]; then
	echo "usage: $0 DIR OUT.apk [AAR...]" >&2
	exit 2
fi
dir=$(cd "$1" && pwd)
out=$2
shift 2

sdk=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}
if [ -z "$sdk" ] && [ -d /opt/homebrew/share/android-commandlinetools ]; then
	sdk=/opt/homebrew/share/android-commandlinetools
fi
if [ -z "$sdk" ] || [ ! -d "$sdk" ]; then
	echo "$0: set ANDROID_HOME to the Android SDK" >&2
	exit 1
fi
bt=$(ls -d "$sdk"/build-tools/* | sort -V | tail -1)
jar=$(ls -d "$sdk"/platforms/android-*/android.jar | sort -V | tail -1)
api=$(basename "$(dirname "$jar")" | sed 's/android-//')

build=$dir/build
rm -rf "$build"
mkdir -p "$build/classes" "$build/dex" "$build/apk"

# Resources and the manifest.
res=
if [ -d "$dir/res" ]; then
	"$bt/aapt2" compile --dir "$dir/res" -o "$build/res.zip"
	res=$build/res.zip
fi
"$bt/aapt2" link -I "$jar" --manifest "$dir/AndroidManifest.xml" \
	--min-sdk-version 24 --target-sdk-version "$api" \
	--java "$build/gen" -o "$build/apk/base.apk" $res

# The AARs: their classes for javac and d8, their native libraries for lib/.
cp=$jar
libs=
n=0
for aar in "$@"; do
	n=$((n + 1))
	d=$build/aar/$n
	mkdir -p "$d"
	unzip -q "$aar" -d "$d"
	cp=$cp:$d/classes.jar
	libs="$libs $d/classes.jar"
	if [ -d "$d/jni" ]; then
		mkdir -p "$build/apk/lib"
		cp -R "$d/jni/." "$build/apk/lib/"
	fi
done

# Java.
find "$dir/src" "$build/gen" -name '*.java' >"$build/sources"
# --release rather than -bootclasspath, which newer JDKs refuse with targets
# above 8: java.* comes from the JDK, android.* from android.jar. d8 lowers
# lambdas and the rest of Java 11 for the min API.
javac --release 11 -nowarn -encoding UTF-8 \
	-classpath "$cp" -d "$build/classes" @"$build/sources"
"$bt/d8" --debug --min-api 24 --lib "$jar" --output "$build/dex" \
	$(find "$build/classes" -name '*.class') $libs

# The APK.
cp "$build/dex/classes.dex" "$build/apk/"
(cd "$build/apk" && zip -q -r base.apk classes.dex $( [ -d lib ] && echo lib ))
"$bt/zipalign" -p -f 4 "$build/apk/base.apk" "$build/aligned.apk"

key=$HOME/.android/debug.keystore
if [ ! -f "$key" ]; then
	mkdir -p "$(dirname "$key")"
	keytool -genkeypair -keystore "$key" -storepass android -keypass android \
		-alias androiddebugkey -dname "CN=Android Debug,O=Android,C=US" \
		-keyalg RSA -keysize 2048 -validity 10000 >/dev/null
fi
mkdir -p "$(dirname "$out")"
"$bt/apksigner" sign --ks "$key" --ks-pass pass:android --key-pass pass:android \
	--out "$out" "$build/aligned.apk"
echo "$out"
