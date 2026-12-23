package kernel

import "testing"

// TestConfigOf makes the configuration of a matrix: the entries of 6.1 only,
// a group whose conditions hold (also by another group), not one whose do
// not, and the values as .config has them.
func TestConfigOf(t *testing.T) {
	matrix := `<compatibility-matrix version="1.0" type="framework" level="8">
    <kernel version="5.15.0" level="8">
        <config><key>CONFIG_OLD</key><value type="tristate">y</value></config>
    </kernel>
    <kernel version="6.1.0" level="8">
        <config><key>CONFIG_BASE</key><value type="tristate">y</value></config>
        <config><key>CONFIG_GONE</key><value type="tristate">n</value></config>
        <config><key>CONFIG_DEVS</key><value type="string">binder,hwbinder</value></config>
        <config><key>CONFIG_HZ</key><value type="range">100-1000</value></config>
        <config><key>CONFIG_SHIFT</key><value type="int">0x10</value></config>
    </kernel>
    <kernel version="6.1.0" level="8">
        <conditions><config><key>CONFIG_EXTRA</key><value type="tristate">y</value></config></conditions>
        <config><key>CONFIG_LATER</key><value type="tristate">y</value></config>
    </kernel>
    <kernel version="6.1.0" level="8">
        <conditions><config><key>CONFIG_ARM64</key><value type="tristate">y</value></config></conditions>
        <config><key>CONFIG_EXTRA</key><value type="tristate">y</value></config>
    </kernel>
    <kernel version="6.1.0" level="8">
        <conditions><config><key>CONFIG_ARM</key><value type="tristate">y</value></config></conditions>
        <config><key>CONFIG_AEABI</key><value type="tristate">y</value></config>
    </kernel>
</compatibility-matrix>`
	got := string(configOf([][]byte{[]byte(matrix)}, "CONFIG_ARM64"))
	want := `CONFIG_64BIT=y
CONFIG_ARM64=y
CONFIG_BASE=y
CONFIG_DEVS="binder,hwbinder"
CONFIG_EXTRA=y
# CONFIG_GONE is not set
CONFIG_HZ=100
CONFIG_LATER=y
CONFIG_SHIFT=0x10
`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
