package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// bacon service makes bacon serve start at login and stay, for those who
// want containers with a restart policy to come back, or the API there before
// any command. Without it, bacon serve starts when a command needs it and
// ends when nothing uses it.

// serviceLabel names the service where the system needs a name.
const serviceLabel = "io.github.shibukawa.bacon"

func cmdService(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "Usage:  bacon service install|uninstall|status|start")
		return 2
	}
	root := openStore().Root
	self, err := baconPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	s := &service{root: root, bacon: self, log: filepath.Join(root, "serve.log")}
	switch args[0] {
	case "install":
		err = s.install()
		if err == nil {
			fmt.Println("bacon serve now starts at login, and runs now.")
		}
	case "uninstall":
		err = s.uninstall()
		if err == nil {
			fmt.Println("bacon serve no longer starts at login. One that runs stays until \"bacon serve stop\".")
		}
	case "status":
		installed, err := s.installed()
		if err != nil {
			break
		}
		running := "not running"
		if e := runningEngine(root); e != nil {
			running = fmt.Sprintf("running (pid %d, %s)", e.PID, e.Host)
		}
		fmt.Printf("starts at login: %v\nbacon serve: %s\n", installed, running)
	case "start": // what the service runs on Windows, and the tray app
		_, err = launchEngine(root, 0)
	case "keep": // what start runs on Windows, see keep.go
		return keepServing(root, self)
	default:
		fmt.Fprintln(os.Stderr, "Usage:  bacon service install|uninstall|status|start")
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 1
	}
	return 0
}

// service is bacon serve as a service of the user, see service_<GOOS>.go.
type service struct {
	root  string // BACON_HOME
	bacon string // this program
	log   string
}

// env is the environment the service needs from this one.
func (s *service) env() map[string]string {
	env := map[string]string{}
	if v := os.Getenv("BACON_HOME"); v != "" {
		env["BACON_HOME"] = s.root
	}
	return env
}
