package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestQueue(t *testing.T, dataDir string, maxQueued int) *jobQueue {
	t.Helper()
	q, err := openJobQueue(dataDir, maxQueued)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(q.close)
	return q
}

func startTestQueue(t *testing.T, dataDir string, maxQueued int) *jobQueue {
	t.Helper()
	q := newTestQueue(t, dataDir, maxQueued)
	if err := q.start(); err != nil {
		t.Fatal(err)
	}
	return q
}

func testJob(id string, acceptedAgo time.Duration) Job {
	return Job{JobID: id, Request: ConvertRequest{ID: "file-" + id}, Status: "pending", StartTime: time.Now().Add(-acceptedAgo)}
}

func nextWithin(t *testing.T, q *jobQueue, timeout time.Duration) (Job, bool) {
	t.Helper()
	got := make(chan Job, 1)
	go func() { got <- q.next() }()
	select {
	case job := <-got:
		return job, true
	case <-time.After(timeout):
		return Job{}, false
	}
}

func TestQueuedJobsSurviveARestartInTheOrderTheyWereAccepted(t *testing.T) {
	dataDir := t.TempDir()
	first := startTestQueue(t, dataDir, 10)
	for _, job := range []Job{testJob("second", time.Minute), testJob("first", time.Hour)} {
		if err := first.add(job); err != nil {
			t.Fatal(err)
		}
	}
	first.close()

	restarted := startTestQueue(t, dataDir, 10)
	for _, want := range []string{"first", "second"} {
		if job := restarted.next(); job.JobID != want {
			t.Fatalf("got %s, want %s", job.JobID, want)
		}
	}
}

func TestARestartRunsInterruptedJobsAgainAndClearsTheirFiles(t *testing.T) {
	dataDir := t.TempDir()
	first := startTestQueue(t, dataDir, 10)
	if err := first.add(testJob("interrupted", time.Minute)); err != nil {
		t.Fatal(err)
	}
	first.next()
	leftover := filepath.Join(first.jobWorkDir("interrupted"), "in", "video")
	os.MkdirAll(filepath.Dir(leftover), 0700)
	os.WriteFile(leftover, []byte("partial download"), 0600)
	first.close()

	restarted := startTestQueue(t, dataDir, 10)
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatalf("the interrupted job's files are still there: %v", err)
	}
	if job := restarted.next(); job.JobID != "interrupted" {
		t.Fatalf("got %s", job.JobID)
	}
}

func TestARestartDeliversCallbacksForFinishedJobs(t *testing.T) {
	payloads := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		json.NewDecoder(r.Body).Decode(&payload)
		payloads <- payload
	}))
	defer server.Close()

	dataDir := t.TempDir()
	first := startTestQueue(t, dataDir, 10)
	finished := testJob("finished", time.Minute)
	finished.Request.CallbackURL = server.URL
	finished.Status = "failure"
	finished.ErrorMsg = "ffmpeg failed"
	if err := first.save(finished); err != nil {
		t.Fatal(err)
	}
	first.close()

	restarted := startTestQueue(t, dataDir, 10)
	select {
	case payload := <-payloads:
		if payload["job_id"] != "finished" || payload["status"] != "failure" || payload["message"] != "ffmpeg failed" {
			t.Fatalf("got %v", payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no callback")
	}
	if _, queued := restarted.snapshot(); queued != 0 {
		t.Fatal("a finished job was queued to run again")
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, err := os.Stat(restarted.jobPath("finished")); !os.IsNotExist(err); _, err = os.Stat(restarted.jobPath("finished")) {
		if time.Now().After(deadline) {
			t.Fatal("the job file is still there after its callback")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAddRefusesJobsBeyondTheQueueLimit(t *testing.T) {
	q := startTestQueue(t, t.TempDir(), 1)
	if err := q.add(testJob("a", 0)); err != nil {
		t.Fatal(err)
	}
	if err := q.add(testJob("b", 0)); !errors.Is(err, errQueueFull) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(q.jobPath("b")); !os.IsNotExist(err) {
		t.Fatal("the refused job was saved")
	}
}

func TestNextDropsJobsThatWaitedTooLong(t *testing.T) {
	q := startTestQueue(t, t.TempDir(), 10)
	q.add(testJob("stale", staleJobAge+time.Minute))
	q.add(testJob("fresh", time.Minute))

	if job := q.next(); job.JobID != "fresh" {
		t.Fatalf("got %s", job.JobID)
	}
	if _, err := os.Stat(q.jobPath("stale")); !os.IsNotExist(err) {
		t.Fatal("the stale job's file is still there")
	}
}

func TestANewProcessOnlyStartsJobsOnceThePreviousOneExits(t *testing.T) {
	dataDir := t.TempDir()
	previous := startTestQueue(t, dataDir, 10)
	previous.add(testJob("accepted-by-previous", 2*time.Minute))

	next := newTestQueue(t, dataDir, 10)
	started := make(chan error, 1)
	go func() { started <- next.start() }()
	if err := next.add(testJob("accepted-while-waiting", time.Minute)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, queued := next.snapshot(); queued != 0 {
		t.Fatal("queued a job to start while the previous process held the lock")
	}

	previous.close()
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	var got []string
	for range 2 {
		job, ok := nextWithin(t, next, time.Second)
		if !ok {
			t.Fatalf("only got %v", got)
		}
		got = append(got, job.JobID)
	}
	if strings.Join(got, ",") != "accepted-by-previous,accepted-while-waiting" {
		t.Fatalf("got %v", got)
	}
}
