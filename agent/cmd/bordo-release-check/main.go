// Command bordo-release-check validates a bordo-release.json with the parser the supervisor uses.
// The release workflow runs it before uploading the manifest.
package main

import (
	"fmt"
	"os"

	"github.com/hasangenc0/bordo/agent/internal/release"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: bordo-release-check <bordo-release.json>")
		os.Exit(2)
	}
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	m, err := release.Parse(raw)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid release manifest:", err)
		os.Exit(1)
	}
	fmt.Println("release manifest ok:", m.Version)
}
