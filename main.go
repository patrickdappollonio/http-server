package main

import (
	"fmt"
	"os"
	"time"
)

// errorPrintTimeout is how long the final error waits for a reader when
// standard error is a full pipe.
const errorPrintTimeout = 5 * time.Second

func main() {
	if err := run(); err != nil {
		printed := make(chan struct{})
		go func() {
			fmt.Fprintln(os.Stderr, "Error:", err)
			close(printed)
		}()

		select {
		case <-printed:
		case <-time.After(errorPrintTimeout):
		}

		os.Exit(1)
	}
}
