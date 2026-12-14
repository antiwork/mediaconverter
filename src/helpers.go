package main

import (
	"fmt"
	"log"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

var conversionScript = "./ffmpeg/convert-video.sh"

// Enough of ffmpeg's output to hold the error that ended it.
const conversionOutputTail = 4096

func boolToInt(val bool) int {
	if val {
		return 1
	}
	return 0
}

// Zero-padded so the slice can't go out of range on a small value.
func randomID() string {
	return fmt.Sprintf("%010x", rand.Int63())[:10]
}

func createTempDirectory(path string) error {
	err := os.MkdirAll(filepath.Dir(path), 0755)
	if err != nil {
		return fmt.Errorf("failed to create temp directory: %v", err)
	}
	return nil
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	return strings.TrimSpace(string(t.buf))
}

// probeDuration returns the video's length in seconds, or 0 if ffprobe can't read it.
func probeDuration(path string) float64 {
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path).Output()
	if err != nil {
		log.Printf("ffprobe failed on %s: %v\n", path, err)
		return 0
	}
	seconds, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return seconds
}

func dirSize(dir string) (files int, bytes int64) {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && !info.IsDir() {
			files++
			bytes += info.Size()
		}
	}
	return files, bytes
}
