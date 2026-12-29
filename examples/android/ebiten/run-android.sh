#!/bin/sh
# run-android.sh [CONTAINER]
#
# Builds the game for bacon's Android and runs it: the AAR with ebitenmobile,
# the APK with ../mkapk.sh (no Gradle), then installs it, starts it and
# follows its log until Ctrl+C. CONTAINER is android unless given.
#
# BACON is the bacon to use (bacon on the PATH unless set). GOARCH-like
# targets: android/arm64 on Apple Silicon and Windows on ARM64,
# android/amd64 on x86-64 hosts (set TARGET).
set -eu
cd "$(dirname "$0")"

name=${1:-android}
bacon=${BACON:-bacon}
case $(uname -m) in
arm64 | aarch64) target=${TARGET:-android/arm64} ;;
*) target=${TARGET:-android/amd64} ;;
esac

sdk=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-/opt/homebrew/share/android-commandlinetools}}
export ANDROID_HOME=$sdk
if [ -z "${ANDROID_NDK_HOME:-}" ]; then
	ANDROID_NDK_HOME=$(ls -d "$sdk"/ndk/* | sort -V | tail -1)
	export ANDROID_NDK_HOME
fi
PATH=$(go env GOPATH)/bin:$PATH

if ! command -v ebitenmobile >/dev/null; then
	go install github.com/hajimehoshi/ebiten/v2/cmd/ebitenmobile
fi

mkdir -p build
ebitenmobile bind -target "$target" -javapkg dev.bacon.ebitendemo -o build/ebitendemo.aar ./mobile
../mkapk.sh android build/ebitendemo.apk build/ebitendemo.aar

"$bacon" android install "$name" build/ebitendemo.apk
"$bacon" android launch "$name" dev.bacon.ebitendemo
exec "$bacon" android logcat -p dev.bacon.ebitendemo "$name"
