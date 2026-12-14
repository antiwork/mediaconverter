package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultDataDir       = "/data"
	defaultMaxQueuedJobs = 1000
	// Gumroad sends a video to MediaConvert 24 hours after GRMC accepts it unless GRMC has called back, and both
	// write to the same S3 prefix, so a job that waited this long is dropped rather than started.
	staleJobAge = 20 * time.Hour
)

var errQueueFull = errors.New("too many jobs queued")

// jobQueue keeps every accepted job as a file until its callback is delivered, so a restart resumes the queue
// instead of losing it.
type jobQueue struct {
	jobsDir   string
	workDir   string
	lockPath  string
	maxQueued int

	lock *os.File

	mu      sync.Mutex
	cond    *sync.Cond
	ready   bool
	queued  []Job
	running map[string]Job
}

func openJobQueue(dataDir string, maxQueued int) (*jobQueue, error) {
	q := &jobQueue{
		jobsDir:   filepath.Join(dataDir, "jobs"),
		workDir:   filepath.Join(dataDir, "work"),
		lockPath:  filepath.Join(dataDir, "lock"),
		maxQueued: maxQueued,
		running:   map[string]Job{},
	}
	q.cond = sync.NewCond(&q.mu)
	for _, dir := range []string{q.jobsDir, q.workDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	return q, nil
}

// start waits for the data directory's lock, then loads the jobs on disk. During a deploy the old container
// still holds the lock and is still working, so until it exits, new jobs are only written to disk.
func (q *jobQueue) start() error {
	lock, err := os.OpenFile(q.lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		log.Println("Waiting for the previous process to release the data directory")
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			lock.Close()
			return err
		}
	}
	q.lock = lock

	// Nothing runs yet, so everything here belongs to jobs the previous process didn't finish.
	if err := os.RemoveAll(q.workDir); err != nil {
		return err
	}
	if err := os.MkdirAll(q.workDir, 0700); err != nil {
		return err
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	saved, err := q.loadJobs()
	if err != nil {
		return err
	}
	for _, job := range saved {
		if job.Status == "success" || job.Status == "failure" {
			go q.deliver(job)
			continue
		}
		job.Status = "pending"
		q.queued = append(q.queued, job)
	}
	q.ready = true
	q.cond.Broadcast()
	log.Printf("Loaded %d saved jobs\n", len(saved))
	return nil
}

func (q *jobQueue) close() {
	if q.lock != nil {
		q.lock.Close()
	}
}

func (q *jobQueue) add(job Job) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.queued) >= q.maxQueued {
		return errQueueFull
	}
	if err := q.save(job); err != nil {
		return err
	}
	if q.ready {
		q.queued = append(q.queued, job)
		q.cond.Signal()
	}
	return nil
}

func (q *jobQueue) next() Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		for len(q.queued) == 0 {
			q.cond.Wait()
		}
		job := q.queued[0]
		q.queued = q.queued[1:]

		if age := time.Since(job.StartTime); age > staleJobAge {
			log.Printf("[jid: %s] Dropping a job accepted %s ago\n", job.JobID, age.Round(time.Minute))
			q.remove(job.JobID)
			continue
		}

		job.Status = "processing"
		q.running[job.JobID] = job
		return job
	}
}

// finish saves the result before anything else, so a restart still delivers the callback.
func (q *jobQueue) finish(job Job, status string, message string) {
	job.Status = status
	job.ErrorMsg = message
	if err := q.save(job); err != nil {
		log.Printf("[jid: %s] Failed to save the job's result: %v\n", job.JobID, err)
	}

	os.RemoveAll(q.jobWorkDir(job.JobID))
	q.mu.Lock()
	delete(q.running, job.JobID)
	q.mu.Unlock()

	// Callback retries can sleep for over 20 minutes, so they don't hold the worker.
	go q.deliver(job)
}

func (q *jobQueue) deliver(job Job) {
	postToCallback(job)
	q.remove(job.JobID)
}

func (q *jobQueue) snapshot() (running []Job, queued int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	running = make([]Job, 0, len(q.running))
	for _, job := range q.running {
		running = append(running, job)
	}
	return running, len(q.queued)
}

func (q *jobQueue) jobWorkDir(jobID string) string {
	return filepath.Join(q.workDir, jobID)
}

func (q *jobQueue) jobPath(jobID string) string {
	return filepath.Join(q.jobsDir, jobID+".json")
}

func (q *jobQueue) save(job Job) error {
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	tmp := q.jobPath(job.JobID) + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return fmt.Errorf("failed to save job: %v", err)
	}
	return os.Rename(tmp, q.jobPath(job.JobID))
}

func (q *jobQueue) remove(jobID string) {
	if err := os.Remove(q.jobPath(jobID)); err != nil && !os.IsNotExist(err) {
		log.Printf("[jid: %s] Failed to remove the job file: %v\n", jobID, err)
	}
}

func (q *jobQueue) loadJobs() ([]Job, error) {
	entries, err := os.ReadDir(q.jobsDir)
	if err != nil {
		return nil, err
	}

	var jobs []Job
	for _, entry := range entries {
		path := filepath.Join(q.jobsDir, entry.Name())
		if !strings.HasSuffix(entry.Name(), ".json") {
			os.Remove(path)
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var job Job
		if err := json.Unmarshal(data, &job); err != nil || job.JobID == "" {
			log.Printf("Removing unreadable job file %s: %v\n", entry.Name(), err)
			os.Remove(path)
			continue
		}
		jobs = append(jobs, job)
	}
	sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].StartTime.Before(jobs[j].StartTime) })
	return jobs, nil
}
