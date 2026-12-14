package main

import (
	"strings"
	"testing"
	"time"
)

func useEncodeSlots(t *testing.T, slots, cpus int) {
	t.Helper()
	originalSlots, originalCPUs := encodeSlots, cpuCount
	encodeSlots, cpuCount = make(chan struct{}, slots), cpus
	t.Cleanup(func() { encodeSlots, cpuCount = originalSlots, originalCPUs })
}

func TestEncodesShareTheCPUsWithinBounds(t *testing.T) {
	useEncodeSlots(t, 30, 80)

	var got []int
	var releases []func()
	for range 30 {
		threads, release := acquireEncodeSlot()
		got = append(got, threads)
		releases = append(releases, release)
	}
	for _, release := range releases {
		release()
	}

	// 80 CPUs: the cap of 32 for the first two, then 80 divided by the number running, never below 4.
	for i, want := range map[int]int{0: 32, 1: 32, 2: 26, 9: 8, 19: 4, 29: 4} {
		if got[i] != want {
			t.Fatalf("encode %d got %d threads, want %d (all: %v)", i+1, got[i], want, got)
		}
	}
	if running := runningEncodes.Load(); running != 0 {
		t.Fatalf("%d encodes still counted as running", running)
	}
}

func TestAnEncodeWaitsForAFreeSlot(t *testing.T) {
	useEncodeSlots(t, 1, 8)
	_, release := acquireEncodeSlot()

	acquired := make(chan int, 1)
	go func() {
		threads, release := acquireEncodeSlot()
		release()
		acquired <- threads
	}()

	select {
	case <-acquired:
		t.Fatal("got a slot while the only one was taken")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case threads := <-acquired:
		if threads != 8 {
			t.Fatalf("got %d threads, want all 8 CPUs once alone", threads)
		}
	case <-time.After(time.Second):
		t.Fatal("never got the slot")
	}
}

func TestCheckFreeDiskFailsBelowTheMinimum(t *testing.T) {
	original := minFreeDisk
	t.Cleanup(func() { minFreeDisk = original })

	minFreeDisk = 0
	if err := checkFreeDisk(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	minFreeDisk = 1 << 62
	if err := checkFreeDisk(t.TempDir()); err == nil || !strings.Contains(err.Error(), "GB free") {
		t.Fatalf("got %v", err)
	}
}
