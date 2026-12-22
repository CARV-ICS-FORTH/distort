// Command distort-recovery reads two local inventories and writes a review report to stdout.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"distort/internal/recovery"
)

func load(path string) (*recovery.Snapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var s recovery.Snapshot
	if err := dec.Decode(&s); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected exactly one JSON inventory")
	}
	return &s, nil
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: distort-recovery backup.json restored.json")
		os.Exit(2)
	}
	before, err := load(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "backup:", err)
		os.Exit(2)
	}
	after, err := load(os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, "restored:", err)
		os.Exit(2)
	}
	report := recovery.Compare(before, after)
	if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if len(report.Problems) > 0 {
		os.Exit(1)
	}
}
