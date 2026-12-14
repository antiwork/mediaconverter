package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTailBufferKeepsTheLastBytes(t *testing.T) {
	buffer := &tailBuffer{max: 10}
	buffer.Write([]byte("0123456789"))
	buffer.Write([]byte("abcde"))
	if got := buffer.String(); got != "56789abcde" {
		t.Fatalf("got %q", got)
	}
}

func TestAFailedConversionReportsTheEndOfItsOutput(t *testing.T) {
	script := filepath.Join(t.TempDir(), "convert.sh")
	body := "#!/bin/sh\nfor i in $(seq 1 2000); do echo \"progress line $i\"; done\necho 'Invalid data found when processing input' >&2\nexit 234\n"
	if err := os.WriteFile(script, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	original := conversionScript
	conversionScript = script
	t.Cleanup(func() { conversionScript = original })

	err := runConversionScript(Job{JobID: "job"}, filepath.Join(t.TempDir(), "missing"), t.TempDir())
	if err == nil {
		t.Fatal("expected an error")
	}
	message := err.Error()
	if !strings.Contains(message, "exit status 234") || !strings.HasSuffix(message, "Invalid data found when processing input") {
		t.Fatalf("got %q", message)
	}
	if strings.Contains(message, "progress line 1\n") || len(message) > conversionOutputTail+100 {
		t.Fatalf("kept more than the end of the output (%d bytes)", len(message))
	}
}
