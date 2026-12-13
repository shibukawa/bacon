//go:build windows

package winevent

import (
	"encoding/xml"
	"fmt"
	"strings"

	"golang.org/x/sys/windows"
)

// Definitions of the provider, its channel and events. Once released, an event
// must not change its fields: installed definitions may be older or newer than
// the tct that writes. Add a new ID instead.
const (
	ProviderName = "tct"
	ChannelName  = "tct/Operational" // the log, as Get-WinEvent -LogName wants it

	channelValue   = 16 // the first value for custom channels
	channelKeyword = 1 << 63
	logSize        = 64 << 20 // scripts and builds start thousands of processes

	levelWarning = 3
	levelInfo    = 4
)

// {B1F2A6D4-5C0E-4B7A-9D39-7E1C8A4F6023}
var providerGUID = windows.GUID{Data1: 0xb1f2a6d4, Data2: 0x5c0e, Data3: 0x4b7a, Data4: [8]byte{0x9d, 0x39, 0x7e, 0x1c, 0x8a, 0x4f, 0x60, 0x23}}

type event struct {
	id      uint16
	level   uint8
	symbol  string
	message string // %1 is the first field; %n a line break
	fields  []field
}

type field struct {
	name string
	typ  fieldType
}

type fieldType uint8

// The values are those of TDH_INTYPE_* and TDH_OUTTYPE_*, which agree here.
const (
	typeString fieldType = 1
	typeUint32 fieldType = 8
)

var (
	evProcessStarted = &event{1, levelInfo, "ProcessStarted",
		"Container %1 (%3) started %7.%n%nContainer ID: %2%nLinux process ID: %4%nParent process ID: %5%nUser ID: %6",
		[]field{{"Container", typeString}, {"ContainerID", typeString}, {"Image", typeString}, {"LinuxProcessID", typeUint32},
			{"LinuxParentProcessID", typeUint32}, {"LinuxUserID", typeUint32}, {"Executable", typeString}}}
	evProcessExited = &event{2, levelInfo, "ProcessExited",
		"%5 of container %1 (%3) ended with exit code %6, signal %7.%n%nContainer ID: %2%nLinux process ID: %4",
		[]field{{"Container", typeString}, {"ContainerID", typeString}, {"Image", typeString}, {"LinuxProcessID", typeUint32},
			{"Executable", typeString}, {"ExitCode", typeUint32}, {"Signal", typeUint32}}}
	evAPIRefused = &event{3, levelWarning, "APIRefused",
		"Refused a connection to the Docker Engine API from %2: %3.%n%nWindows process ID: %1",
		[]field{{"PeerProcessID", typeUint32}, {"PeerAddress", typeString}, {"Reason", typeString}}}

	events = []*event{evProcessStarted, evProcessExited, evAPIRefused}
)

// manifest is the instrumentation manifest for wevtutil. dll holds the same
// definitions in binary form, for those who read the log.
func manifest(dll string) []byte {
	esc := func(s string) string {
		var b strings.Builder
		xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	var b, templates, evs, strs strings.Builder
	for _, e := range events {
		fmt.Fprintf(&templates, "          <template tid=\"%s\">\n", e.symbol)
		for _, f := range e.fields {
			t := "win:UnicodeString"
			if f.typ == typeUint32 {
				t = "win:UInt32"
			}
			fmt.Fprintf(&templates, "            <data name=\"%s\" inType=\"%s\"/>\n", f.name, t)
		}
		templates.WriteString("          </template>\n")
		level := "win:Informational"
		if e.level == levelWarning {
			level = "win:Warning"
		}
		fmt.Fprintf(&evs, "          <event value=\"%d\" symbol=\"%s\" channel=\"Operational\" level=\"%s\" template=\"%s\" message=\"$(string.%s)\"/>\n",
			e.id, e.symbol, level, e.symbol, e.symbol)
		fmt.Fprintf(&strs, "        <string id=\"%s\" value=\"%s\"/>\n", e.symbol, esc(e.message))
	}
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?>
<instrumentationManifest xmlns="http://schemas.microsoft.com/win/2004/08/events">
  <instrumentation xmlns:win="http://manifests.microsoft.com/win/2004/08/windows/events" xmlns:xs="http://www.w3.org/2001/XMLSchema">
    <events>
      <provider name="%s" guid="%s" symbol="TctProvider" resourceFileName="%s" messageFileName="%[3]s">
        <channels>
          <channel name="%[4]s" chid="Operational" symbol="TctOperational" value="%[5]d" type="Operational" enabled="true">
            <logging>
              <maxSize>%[6]d</maxSize>
            </logging>
          </channel>
        </channels>
        <templates>
%[7]s        </templates>
        <events>
%[8]s        </events>
      </provider>
    </events>
  </instrumentation>
  <localization>
    <resources culture="en-US">
      <stringTable>
%[9]s      </stringTable>
    </resources>
  </localization>
</instrumentationManifest>
`, ProviderName, providerGUID.String(), esc(dll), ChannelName, channelValue, logSize, templates.String(), evs.String(), strs.String())
	return []byte(b.String())
}
