package container

import (
	"fmt"
	"time"

	"golang.org/x/sys/windows/registry"
)

// hostTimeZone is Windows's time zone (its key name, Tokyo Standard Time) by
// IANA's name: those of windowsZones that people mostly have, else the
// offset of now (Etc/GMT-9), which knows no summer time.
func hostTimeZone() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\TimeZoneInformation`, registry.QUERY_VALUE)
	if err == nil {
		name, _, err := k.GetStringValue("TimeZoneKeyName")
		k.Close()
		if iana, ok := windowsZones[name]; err == nil && ok {
			return iana
		}
	}
	_, off := time.Now().Zone()
	if off%3600 != 0 {
		return ""
	}
	if off == 0 {
		return "Etc/UTC"
	}
	return fmt.Sprintf("Etc/GMT%+d", -off/3600) // POSIX's sign: GMT-9 is 9 hours ahead
}

// windowsZones are Windows's zones by IANA's names (CLDR's windowsZones.xml,
// territory 001), the common ones.
var windowsZones = map[string]string{
	"Tokyo Standard Time": "Asia/Tokyo", "Korea Standard Time": "Asia/Seoul", "China Standard Time": "Asia/Shanghai",
	"Taipei Standard Time": "Asia/Taipei", "Singapore Standard Time": "Asia/Singapore", "India Standard Time": "Asia/Calcutta",
	"SE Asia Standard Time": "Asia/Bangkok", "Arabian Standard Time": "Asia/Dubai", "Israel Standard Time": "Asia/Jerusalem",
	"Turkey Standard Time": "Europe/Istanbul", "Russian Standard Time": "Europe/Moscow",
	"GMT Standard Time": "Europe/London", "Greenwich Standard Time": "Atlantic/Reykjavik", "W. Europe Standard Time": "Europe/Berlin",
	"Romance Standard Time": "Europe/Paris", "Central Europe Standard Time": "Europe/Budapest",
	"Central European Standard Time": "Europe/Warsaw", "E. Europe Standard Time": "Europe/Chisinau", "FLE Standard Time": "Europe/Kiev",
	"GTB Standard Time": "Europe/Bucharest", "South Africa Standard Time": "Africa/Johannesburg",
	"Eastern Standard Time": "America/New_York", "Central Standard Time": "America/Chicago", "Mountain Standard Time": "America/Denver",
	"US Mountain Standard Time": "America/Phoenix", "Pacific Standard Time": "America/Los_Angeles", "Alaskan Standard Time": "America/Anchorage",
	"Hawaiian Standard Time": "Pacific/Honolulu", "Atlantic Standard Time": "America/Halifax", "Canada Central Standard Time": "America/Regina",
	"Central Standard Time (Mexico)": "America/Mexico_City", "E. South America Standard Time": "America/Sao_Paulo",
	"Argentina Standard Time": "America/Buenos_Aires", "SA Pacific Standard Time": "America/Bogota",
	"AUS Eastern Standard Time": "Australia/Sydney", "E. Australia Standard Time": "Australia/Brisbane",
	"Cen. Australia Standard Time": "Australia/Adelaide", "W. Australia Standard Time": "Australia/Perth",
	"New Zealand Standard Time": "Pacific/Auckland", "UTC": "Etc/UTC",
}
