package main

import (
	"os"

	"github.com/neu-box/NeuBox/native/client/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
