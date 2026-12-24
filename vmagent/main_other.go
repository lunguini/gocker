//go:build !linux

// Command vmagent runs inside the Linux VM; see main_linux.go.
package main

import "log"

func main() { log.Fatal("vmagent only runs on Linux") }
