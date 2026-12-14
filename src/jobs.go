package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

type Job struct {
	JobID     string
	Request   ConvertRequest
	Status    string
	ErrorMsg  string
	StartTime time.Time
}

var MaxSimultaneousJobs int

var callbackClient = &http.Client{Timeout: 30 * time.Second}

var jobs *jobQueue

func init() {
	if envMaxSimultaneousJobs := os.Getenv("MAX_SIMULTANEOUS_JOBS"); envMaxSimultaneousJobs != "" {
		var err error
		MaxSimultaneousJobs, err = strconv.Atoi(envMaxSimultaneousJobs)
		if err != nil {
			log.Fatalf("Error: converting MAX_SIMULTANEOUS_JOBS to int: %v", err)
		}
	} else {
		log.Fatalf("Error: MAX_SIMULTANEOUS_JOBS is not set")
	}

	if os.Getenv("WEBHOOK_SECRET") == "" {
		log.Fatalf("Error: WEBHOOK_SECRET is not set")
	}
}

func jobWorker() {
	for {
		processJob(jobs.next())
	}
}

func processJob(job Job) {
	log.Printf("[jid: %s] Processing job (%s)\n", job.JobID, job.Request.S3VideoURI)

	videoPath, HLSDir := setupPaths(job.JobID)

	if err := checkFreeDisk(jobs.workDir); err != nil {
		handleJobFailure(job, err.Error())
		return
	}

	if err := createTempDirectory(videoPath); err != nil {
		handleJobFailure(job, err.Error())
		return
	}

	if err := downloadVideo(job, videoPath); err != nil {
		handleJobFailure(job, err.Error())
		return
	}

	if err := runConversionScript(job, videoPath, HLSDir); err != nil {
		handleJobFailure(job, err.Error())
		return
	}

	if err := uploadHLSFiles(job, HLSDir); err != nil {
		handleJobFailure(job, err.Error())
		return
	}

	finishJobSuccessfully(job)

	log.Printf("[jid: %s] Finished processing successfully\n", job.JobID)
}

func setupPaths(jobID string) (string, string) {
	dir := jobs.jobWorkDir(jobID)
	return filepath.Join(dir, "in", "video"), filepath.Join(dir, "out")
}

func downloadVideo(job Job, videoPath string) error {
	log.Printf("[jid: %s] Downloading video\n", job.JobID)
	start := time.Now()

	var err error
	if job.Request.VideoURL != "" {
		err = downloadFromURL(job.Request.VideoURL, videoPath)
	} else {
		err = downloadFromS3(job.Request.S3VideoURI, videoPath)
	}
	if err != nil {
		return err
	}

	if info, err := os.Stat(videoPath); err == nil {
		elapsed := time.Since(start).Seconds()
		log.Printf("[jid: %s] Downloaded %.1f MB in %.1fs (%.1f MB/s)\n", job.JobID, float64(info.Size())/1e6, elapsed, float64(info.Size())/1e6/elapsed)
	}
	return nil
}

func runConversionScript(job Job, inputPath, outputDir string) error {
	threads, release := acquireEncodeSlot()
	defer release()
	videoSeconds := probeDuration(inputPath)
	log.Printf("[jid: %s] Running conversion script with %d threads on %.0fs of video...\n", job.JobID, threads, videoSeconds)
	start := time.Now()

	output := &tailBuffer{max: conversionOutputTail}
	cmd := exec.Command(conversionScript)
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.Env = append(os.Environ(),
		fmt.Sprintf("input_video=%s", inputPath),
		fmt.Sprintf("output_dir=%s", outputDir),
		fmt.Sprintf("threads=%d", threads),
		fmt.Sprintf("hls_480p=%d", boolToInt(slices.Contains(job.Request.Presets, "hls_480p"))),
		fmt.Sprintf("hls_720p=%d", boolToInt(slices.Contains(job.Request.Presets, "hls_720p"))),
		fmt.Sprintf("hls_1080p=%d", boolToInt(slices.Contains(job.Request.Presets, "hls_1080p"))),
	)

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to run conversion script: %v: %s", err, output)
	}

	elapsed := time.Since(start).Seconds()
	log.Printf("[jid: %s] Encoded %.0fs of video in %.1fs (%.2fx realtime, %d threads)\n", job.JobID, videoSeconds, elapsed, videoSeconds/elapsed, threads)
	return nil
}

func uploadHLSFiles(job Job, localDir string) error {
	log.Printf("[jid: %s] Uploading HLS files\n", job.JobID)
	start := time.Now()

	if err := uploadToS3(localDir, job.Request.S3HLSDirURI); err != nil {
		return fmt.Errorf("failed to upload HLS files: %v", err)
	}

	files, bytes := dirSize(localDir)
	log.Printf("[jid: %s] Uploaded %d files, %.1f MB, in %.1fs\n", job.JobID, files, float64(bytes)/1e6, time.Since(start).Seconds())
	return nil
}

func finishJobSuccessfully(job Job) {
	jobs.finish(job, "success", "")
}

func handleJobFailure(job Job, errorMsg string) {
	log.Printf("[jid: %s] Job failed. Error: %s\n", job.JobID, errorMsg)

	jobs.finish(job, "failure", errorMsg)
}

func postToCallback(job Job) {
	log.Printf("[jid: %s] Posting callback...\n", job.JobID)

	var payload = map[string]interface{}{}
	payload["id"] = job.Request.ID
	payload["job_id"] = job.JobID
	payload["status"] = job.Status
	if job.Status != "success" {
		payload["message"] = job.ErrorMsg
	}

	jsonPayload, _ := json.Marshal(payload)

	secret := []byte(os.Getenv("WEBHOOK_SECRET"))
	h := hmac.New(sha256.New, secret)
	h.Write(jsonPayload)
	signature := hex.EncodeToString(h.Sum(nil))

	retryIntervals := []time.Duration{time.Minute * 1, time.Minute * 5, time.Minute * 15, time.Minute * 30}

	for i, interval := range retryIntervals {
		err := sendCallback(job.Request.CallbackURL, jsonPayload, signature)
		if err == nil {
			log.Printf("[jid: %s] Successfully posted callback\n", job.JobID)
			return
		}

		if i == len(retryIntervals)-1 {
			log.Printf("[jid: %s] Failed to post callback after all retries: %v\n", job.JobID, err)
			return
		}

		log.Printf("[jid: %s] Failed to post callback (attempt %d): %v. Retrying in %v...\n", job.JobID, i+1, err, interval)
		time.Sleep(interval)
	}
}

func sendCallback(callbackURL string, payload []byte, signature string) error {
	req, err := http.NewRequest("POST", callbackURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Grmc-Signature", fmt.Sprintf("t=%d,v0=%s", time.Now().UnixMilli(), signature))

	resp, err := callbackClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected response: %s", resp.Status)
	}
	return nil
}
