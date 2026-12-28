// Command minusone is a streaming SQL database that keeps its views current.
package main

import (
	"fmt"
	"os"
)

const usage = `minusone keeps SQL views up to date while the data changes.

usage:
  minusone sim     crash a simulated database over and over and check every view

Run a command with -h to see its flags.
`

func main() {
	commands := map[string]func([]string) error{
		"sim": simulate,
	}
	if len(os.Args) < 2 || commands[os.Args[1]] == nil {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err := commands[os.Args[1]](os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "minusone:", err)
		os.Exit(1)
	}
}
