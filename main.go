package main

import (
	"os"

	"github.com/RPCU/volsync-ui/cmd"
)

func main() {
	os.Exit(cmd.Execute(os.Args[1:]))
}
