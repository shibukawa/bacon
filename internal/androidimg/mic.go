package androidimg

import (
	"maps"
	"path"
	"regexp"
	"strings"
)

// NoMicSKU is the vendor SKU (androidboot.product.vendor.sku) of a device
// without a microphone, which bacon's kernel gives Android when the host has
// none. Android then reads the vendor's configuration of that SKU first:
// vendor/etc/permissions/sku_<sku> for its features, vendor/etc/audio/sku_<sku>
// for the audio policy. The same image serves hosts with and without one.
const NoMicSKU = "nomic"

// The microphone in the vendor's audio policy: the device, its port and its
// route to the input.
var (
	micItem  = regexp.MustCompile(`\n\s*<item>Built-In Mic</item>`)
	micPort  = regexp.MustCompile(`(?s)\n\s*<devicePort tagName="Built-In Mic"[^>]*?(/>|>.*?</devicePort>)`)
	micRoute = regexp.MustCompile(`\n\s*<route [^>]*sources="Built-In Mic"\s*/>`)
	xinclude = regexp.MustCompile(`<xi:include href="([^"]+)"`)
)

// addNoMic adds the configuration of NoMicSKU: Android has no
// android.hardware.microphone, and the audio policy no built-in microphone
// (apps that record are told there is nothing to record from, rather than
// recording silence). The audio policy of the SKU is the vendor's, its files
// copied beside it, the primary module's without the microphone. Where the
// vendor's policy is not as expected, the SKU has only the feature.
func addNoMic(t *tree, logf func(string, ...any)) {
	etc := t.get("vendor/etc")
	model := t.get("vendor/etc/audio_policy_configuration.xml")
	if etc == nil || model == nil {
		logf("no microphone: vendor/etc has no audio policy; the SKU %s is not made", NoMicSKU)
		return
	}
	mkdir := func(p string) {
		if t.get(p) != nil {
			return
		}
		e := &entry{mode: etc.mode, uid: etc.uid, gid: etc.gid, mtime: etc.mtime, xattrs: maps.Clone(etc.xattrs)}
		t.m[clean(p)] = e
	}
	write := func(p string, b []byte) {
		t.write(p, b)
		e := t.get(p)
		e.mode, e.uid, e.gid = model.mode, model.uid, model.gid
		e.xattrs = maps.Clone(model.xattrs)
	}
	perms := "vendor/etc/permissions/sku_" + NoMicSKU
	mkdir(perms)
	write(perms+"/bacon.nomic.xml", []byte(`<?xml version="1.0" encoding="utf-8"?>
<!-- bacon: a host without a microphone -->
<permissions>
    <unavailable-feature name="android.hardware.microphone" />
</permissions>
`))

	top, err := t.read("vendor/etc/audio_policy_configuration.xml")
	if err != nil {
		return
	}
	primary, err := t.read("vendor/etc/primary_audio_policy_configuration.xml")
	if err != nil {
		logf("no microphone: no primary_audio_policy_configuration.xml; the audio policy keeps the microphone")
		return
	}
	edited := noMicPolicy(string(primary))
	if strings.Contains(edited, "Built-In Mic") {
		logf("no microphone: the primary audio policy names the microphone where bacon does not look; the audio policy keeps it")
		return
	}
	audio := "vendor/etc/audio"
	sku := audio + "/sku_" + NoMicSKU
	mkdir(audio)
	mkdir(sku)
	write(sku+"/audio_policy_configuration.xml", top)
	for _, m := range xinclude.FindAllStringSubmatch(string(top), -1) {
		name := m[1]
		if strings.Contains(name, "/") {
			continue
		}
		if name == "primary_audio_policy_configuration.xml" {
			write(path.Join(sku, name), []byte(edited))
			continue
		}
		if b, err := t.read("vendor/etc/" + name); err == nil {
			write(path.Join(sku, name), b)
		}
	}
}

// noMicPolicy is a primary module's audio policy without the built-in
// microphone.
func noMicPolicy(x string) string {
	for _, re := range []*regexp.Regexp{micItem, micPort, micRoute} {
		x = re.ReplaceAllString(x, "")
	}
	return x
}
