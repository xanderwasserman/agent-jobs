// Command agent-jobs runs AI CLI jobs in the background on a runner machine
// and forwards commands to it from client machines.
package main

import (
	"context"
	"os"

	"github.com/xanderwasserman/agent-jobs/internal/cli"
)

func main() {
	os.Exit(cli.Main(context.Background(), os.Args[1:]))
}
