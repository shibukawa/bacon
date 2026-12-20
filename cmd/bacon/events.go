package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"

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
		if runtime.GOOS == "darwin" {
			fmt.Fprintf(os.Stderr, "bacon: run this as root: sudo bacon %s events\n", args[0])
		} else {
			fmt.Fprintln(os.Stderr, "bacon: run this in a terminal opened as administrator")
		}
		return 1
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	if args[0] == "install" && runtime.GOOS == "darwin" {
		fmt.Printf("The unified log now keeps what containers do. See it in Console, or with:\nlog show --info --predicate '%s'\n", winevent.ChannelName)
	} else if args[0] == "install" {
		fmt.Printf("Containers now appear in Event Viewer under Applications and Services Logs > bacon > Operational.\nIn PowerShell: Get-WinEvent -LogName %s\n", winevent.ChannelName)
	}
	return 0
}
