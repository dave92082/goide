// Command goide answers questions about Go code by symbol name, using the
// GoLand language server as its engine.
package main

import (
	"os"

	"github.com/dave92082/goide/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
