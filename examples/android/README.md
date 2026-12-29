# Android apps on bacon

Two small apps to try `bacon android install`, `launch` and `logcat` with, built without Gradle or
Android Studio: `mkapk.sh` makes a debug APK with the SDK's own tools (aapt2, javac, d8, zipalign,
apksigner).

| | |
|---|---|
| `hello/` | An Android SDK app in Java: a counter, its views made in code. Logs under the tag `BaconHello`. |
| `ebiten/` | An Ebitengine game: squares bounce, a tap adds one. `ebitenmobile bind` makes the AAR, `mkapk.sh` the APK around it. Go's log goes to the tag `GoLog`. |

You need the Android SDK with build-tools, a platform and (for the game) the NDK, in `ANDROID_HOME`
(Homebrew's `android-commandlinetools` is found without it), a JDK, and Go.

```
bacon android run -d                    # Android, as the container android

# The Java app
./mkapk.sh hello build/hello.apk
bacon android install --launch android build/hello.apk
bacon android logcat -p dev.bacon.hello android

# The game: AAR, APK, install, launch, log until Ctrl+C
ebiten/run-android.sh
```

`bacon android view android` opens the screen. On the host first: `cd ebiten && go run ./cmd/desktop`.

The images have the host's processor: `run-android.sh` builds the game for `android/arm64` on ARM64
hosts and `android/amd64` on x86-64 ones.
