package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRateBounds(t *testing.T) {
	for _, input := range []string{"slow", "NaN", "Inf", "-1", "1e-500", "1e-30", "1e30"} {
		if _, err := executionInterval(input, 2); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
	if d, err := executionInterval("0.0033333333333333335", 2); err != nil || d != 10*time.Minute {
		t.Fatal(d, err)
	}
	if d, err := executionInterval("0", 2); err != nil || d != 0 {
		t.Fatal(d, err)
	}
}

func TestReleaseBarrier(t *testing.T) {
	path := filepath.Join(t.TempDir(), "start")
	if err := awaitRelease(path, 5*time.Millisecond); err == nil {
		t.Fatal("released without a signal")
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := awaitRelease(path, time.Second); err != nil {
		t.Fatal(err)
	}
}
