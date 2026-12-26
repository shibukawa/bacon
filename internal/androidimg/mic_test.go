package androidimg

import (
	"io/fs"
	"os"
	"strings"
	"testing"
)

func TestAddNoMic(t *testing.T) {
	primary, err := os.ReadFile("testdata/primary_audio_policy_configuration.xml") // the SDK's (goldfish)
	if err != nil {
		t.Fatal(err)
	}
	label := map[string][]byte{"security.selinux": []byte("u:object_r:vendor_configs_file:s0\x00")}
	tr := newTree()
	tr.m[""] = &entry{mode: fs.ModeDir | 0o755}
	tr.m["vendor"] = &entry{mode: fs.ModeDir | 0o755}
	tr.m["vendor/etc"] = &entry{mode: fs.ModeDir | 0o755, gid: 2000, xattrs: label}
	tr.write("vendor/etc/audio_policy_configuration.xml", []byte(`<audioPolicyConfiguration>
    <modules>
        <xi:include href="primary_audio_policy_configuration.xml"/>
        <xi:include href="r_submix_audio_policy_configuration.xml"/>
        <xi:include href="bluetooth_audio_policy_configuration_7_0.xml"/>
    </modules>
    <xi:include href="audio_policy_volumes.xml"/>
    <xi:include href="default_volume_tables.xml"/>
</audioPolicyConfiguration>
`))
	tr.get("vendor/etc/audio_policy_configuration.xml").xattrs = label
	tr.write("vendor/etc/primary_audio_policy_configuration.xml", primary)
	tr.write("vendor/etc/r_submix_audio_policy_configuration.xml", []byte("<module name=\"r_submix\"/>"))
	tr.write("vendor/etc/audio_policy_volumes.xml", []byte("<volumes/>"))
	addNoMic(tr, t.Logf)

	sku := "vendor/etc/audio/sku_" + NoMicSKU + "/"
	for _, p := range []string{"vendor/etc/audio", sku, "vendor/etc/permissions/sku_" + NoMicSKU} {
		if e := tr.get(p); e == nil || !e.mode.IsDir() || string(e.xattrs["security.selinux"]) != string(label["security.selinux"]) {
			t.Errorf("%s: %+v", p, e)
		}
	}
	feat, err := tr.read("vendor/etc/permissions/sku_" + NoMicSKU + "/bacon.nomic.xml")
	if err != nil || !strings.Contains(string(feat), `<unavailable-feature name="android.hardware.microphone" />`) {
		t.Errorf("feature: %q %v", feat, err)
	}
	got, err := tr.read(sku + "primary_audio_policy_configuration.xml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "Built-In Mic") {
		t.Errorf("the microphone stays:\n%s", got)
	}
	for _, keep := range []string{"<item>Speaker</item>", `tagName="Telephony Rx"`, `sources="FM Tuner"/>`, `sources="primary output"/>`} {
		if !strings.Contains(string(got), keep) {
			t.Errorf("%s is gone:\n%s", keep, got)
		}
	}
	for _, p := range []string{"audio_policy_configuration.xml", "r_submix_audio_policy_configuration.xml", "audio_policy_volumes.xml"} {
		if !tr.exists(sku + p) {
			t.Errorf("%s is not beside the SKU's policy", p)
		}
	}
	if tr.exists(sku + "default_volume_tables.xml") {
		t.Error("a file the vendor has not")
	}
	if b, _ := tr.read("vendor/etc/primary_audio_policy_configuration.xml"); string(b) != string(primary) {
		t.Error("the vendor's own policy changed")
	}
}
