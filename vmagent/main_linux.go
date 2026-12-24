// Command vmagent runs inside the VM. It is embedded in the gocker binary,
// mounted into the VM read-only, and has two roles:
//
//	vmagent init [dockerd flags]  the VM's main process: runs Docker Engine
//	vmagent link                  one end of the host link, over stdio
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: vmagent init|link")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "init":
		err = runInit(os.Args[2:])
	case "link":
		err = runLink()
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "vmagent:", err)
		os.Exit(1)
	}
}
