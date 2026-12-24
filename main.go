package main

import (
	"context"
	"fmt"
	"os"

	"github.com/lunguini/gocker/cmd"
	"github.com/lunguini/gocker/engine"
)

var version = "dev"

func main() {
	if err := run(context.Background()); err != nil {
		// A container that ran and failed has already printed its own output;
		// scripts need its exit code, not a second error message. Only a bare
		// ExitError counts: a wrapped one is gocker's own failure.
		if exit, ok := err.(*engine.ExitError); ok {
			os.Exit(exit.Code)
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	if handled, err := cmd.Passthrough(ctx, version, os.Args[1:]); handled {
		return err
	}
	return cmd.NewApp(version).Run(ctx, os.Args)
}
