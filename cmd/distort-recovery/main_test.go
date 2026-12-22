package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestF50InventoryDecoder(t *testing.T) {
	if _, err := load("../../internal/recovery/testdata/kernel.json"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "bad.json")
	for _, data := range []string{"", "{", "{} {}", "{} trailing", `{"Unrecognized":[]}`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := load(path); err == nil {
			t.Errorf("accepted %q", data)
		}
	}
}
