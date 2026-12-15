package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/shibukawa/bacon/internal/winevent"
)

func cmdEvents(args []string) int {
	if len(args) != 1 {
		usage()
	}
	var err error
	switch args[0] {
	case "install":
		err = winevent.Install()
	case "uninstall":
		err = winevent.Uninstall()
	default:
		usage()
	}
	if errors.Is(err, winevent.ErrNotElevated) {
		fmt.Fprintln(os.Stderr, "bacon: run this in a terminal opened as administrator")
		return 1
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	if args[0] == "install" {
		fmt.Printf("Containers now appear in Event Viewer under Applications and Services Logs > bacon > Operational.\nIn PowerShell: Get-WinEvent -LogName %s\n", winevent.ChannelName)
	}
	return 0
}
