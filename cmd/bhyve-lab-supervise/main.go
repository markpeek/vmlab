package main

import (
	"bhyve-automation-go/internal/supervisor"
	"flag"
	"fmt"
	"os"
)

func main() {
	status := flag.String("status", "", "Durable exit record path")
	flag.Parse()
	if *status == "" {
		_, _ = fmt.Fprintln(os.Stderr, "--status is required")
		os.Exit(125)
	}
	code, e := supervisor.Run(*status, flag.Args())
	if e != nil {
		_, _ = fmt.Fprintln(os.Stderr, "bhyve-lab-supervise:", e)
	}
	os.Exit(code)
}
