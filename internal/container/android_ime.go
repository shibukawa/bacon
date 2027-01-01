package container

import (
	"io"
	"time"
)

// androidIME is bacon's input method in Android images
// (bacon-contrib's ime-android, vendor/app/BaconIme).
const androidIME = "io.github.shibukawa.bacon.ime/.BaconIme"

// androidIMEScript waits for Android to have booted, and makes bacon's input
// method the one in use: the computer's keyboard, its input methods and its
// clipboard (kernel's ime.go). Images without it are left as they are. It
// does so once, on the first boot of the container (persist.bacon.ime, kept
// in /data, which survives a stop): then the user's choice holds. BaconIme
// is not direct boot aware: Android knows it only once the user is
// unlocked, which can come seconds after sys.boot_completed ("ime enable"
// then fails: an unrecognized IME ID), so the script waits for "ime list"
// to have it, two minutes at most.
const androidIMEScript = `[ -f /vendor/app/BaconIme/BaconIme.apk ] || exit 0
until [ "$(getprop sys.boot_completed)" = 1 ]; do sleep 2; done
[ "$(getprop persist.bacon.ime)" = 1 ] && exit 0
i=0
until ime list -s -a | grep -qxF ` + androidIME + `; do
	i=$((i+1)); [ $i -ge 120 ] && exit 1; sleep 1
done
ime enable ` + androidIME + ` >/dev/null && ime set ` + androidIME + ` >/dev/null && setprop persist.bacon.ime 1`

// startAndroidIME runs androidIMEScript in an Android container with a
// screen, beside init. Android 15 and later's shell does not run until
// apexd has mounted the runtime APEX (its linker is in it): until then the
// script ends at once with 127, and is started again.
func (c *Container) startAndroidIME() {
	if !c.Spec.Android || c.Spec.Screen == nil {
		return
	}
	go func() {
		for range 150 { // 5 minutes
			p, _, err := c.Exec(ExecSpec{
				Argv: []string{"/system/bin/sh", "-c", androidIMEScript}, User: "0", Privileged: true,
				Stdout: io.Discard, Stderr: io.Discard,
			})
			if err == nil {
				<-p.Done
				if p.ExitCode() != 127 {
					return
				}
			} else if c.K == nil || !c.K.Running() {
				return
			}
			time.Sleep(2 * time.Second)
		}
	}()
}
