// ai-houkai-hook is the command a client runs on its lifecycle events. It
// always exits 0.
package main

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/nexusriot/ai-houkai-go/internal/hooks"
)

func main() {
	// A client that stops listening must not turn into a failed hook.
	// Caught rather than ignored, because the drain would inherit the latter.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	hooks.Main(os.Args[1:], os.Stdin, os.Stdout)
}
