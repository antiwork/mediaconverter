package main

import (
	"fmt"
	"log"
	"os"
	"runtime"
	"strconv"
	"sync/atomic"
	"syscall"
)

const (
	minEncodeThreads = 4
	// Roughly what x264 picks for 1080p on its own; more frame threads stop helping.
	maxEncodeThreads = 32

	defaultMinFreeDiskGB = 100
)

var (
	cpuCount       = runtime.NumCPU()
	encodeSlots    = make(chan struct{}, max(1, envInt("ENCODE_SLOTS", cpuCount/4)))
	runningEncodes atomic.Int32
	minFreeDisk    = uint64(envInt("MIN_FREE_DISK_GB", defaultMinFreeDiskGB)) << 30
)

// acquireEncodeSlot waits for one of ENCODE_SLOTS and returns how many threads the encode should use: a share
// of the CPUs among the encodes running, so a lone job gets about what ffmpeg would pick by itself and a full
// set of slots doesn't oversubscribe the machine many times over.
func acquireEncodeSlot() (threads int, release func()) {
	encodeSlots <- struct{}{}
	running := int(runningEncodes.Add(1))
	threads = min(max(cpuCount/running, minEncodeThreads), maxEncodeThreads)
	return threads, func() {
		runningEncodes.Add(-1)
		<-encodeSlots
	}
}

func checkFreeDisk(dir string) error {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return fmt.Errorf("failed to check free disk space: %v", err)
	}
	if free := stat.Bavail * uint64(stat.Bsize); free < minFreeDisk {
		return fmt.Errorf("only %d GB free in %s", free>>30, dir)
	}
	return nil
}

func envInt(name string, fallback int) int {
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		log.Fatalf("Error: %s must be a non-negative integer, got %q", name, value)
	}
	return n
}
