// Command codemode-child is the guest process of the codemode subprocess
// executor. It speaks the wire protocol on stdin/stdout, runs exactly one
// script through the in-process goja backend and exits with the code the
// host reads from Wait. It takes no arguments and reads no files: the
// host hands it everything over the protocol.
package main

import (
	"os"

	"github.com/dailz1/go-agent/codemode/internal/child"
)

func main() {
	os.Exit(child.Serve(os.Stdin, os.Stdout, nil))
}
