package main

import (
	"flag"
	"fmt"
	"os"
	"vmlab/internal/supervisor"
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
		_, _ = fmt.Fprintln(os.Stderr, "vmlab-supervise:", e)
	}
	os.Exit(code)
}
