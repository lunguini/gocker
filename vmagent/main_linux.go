// Command vmagent runs inside the VM. It is embedded in the gocker binary,
// mounted into the VM read-only, and has two roles in the
// engine VM:
//
//	vmagent init [dockerd flags]  the VM's main process: runs Docker Engine
//	vmagent link                  one end of the host link, over stdio
//
// and three in a sandbox:
//
//	vmagent hold                  the VM's main process
//	vmagent enter [--wait] CMD    starts a program in it
//	vmagent guard [flags]         its network, over stdio
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: vmagent init|link|hold|enter|guard")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "init":
		err = runInit(os.Args[2:])
	case "link":
		err = runLink()
	case "hold":
		err = runHold()
	case "enter":
		err = runEnter(os.Args[2:])
	case "guard":
		err = runGuard(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "vmagent:", err)
		os.Exit(1)
	}
}
