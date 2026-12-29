// Command brokendaemon stands in for a bad release: signed like a real one,
// it fails at start the way a broken build would, so tests can check that
// the launcher rolls it back.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "fatal: this release is deliberately broken (it cannot read its state)")
	os.Exit(3)
}
