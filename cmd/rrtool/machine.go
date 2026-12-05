package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/nirmalraj142007-byte/routerewind/bench"
)

// runMachine prints the results-file header line and, with -out, writes the
// machine record (results/raw/machine.txt).
func runMachine(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("machine", flag.ContinueOnError)
	out := fs.String("out", "", "write the machine record here")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New("machine: unexpected arguments")
	}
	if *out != "" {
		if err := os.MkdirAll(filepath.Dir(*out), 0o750); err != nil {
			return fmt.Errorf("machine: %w", err)
		}
		if err := os.WriteFile(*out, []byte(bench.MachineReport()), 0o644); err != nil { //nolint:gosec // committed evidence
			return fmt.Errorf("machine: %w", err)
		}
	}
	if _, err := fmt.Fprintln(stdout, bench.Header()); err != nil {
		return fmt.Errorf("machine: %w", err)
	}
	return nil
}
