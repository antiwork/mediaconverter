package main

import (
	"context"
	"log"
	"os"

	awsConfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

var awsClient *s3.Client

const defaultPort = "7454"

func init() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	cfg, err := awsConfig.LoadDefaultConfig(context.TODO(),
		awsConfig.WithRegion(os.Getenv("AWS_REGION")),
	)
	if err != nil {
		log.Fatalf("Error initializing AWS config: %v", err)
	}

	awsClient = s3.NewFromConfig(cfg)
}

func main() {
	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = defaultDataDir
	}
	var err error
	if jobs, err = openJobQueue(dataDir, envInt("MAX_QUEUED_JOBS", defaultMaxQueuedJobs)); err != nil {
		log.Fatalf("Error opening the job queue in %s: %v", dataDir, err)
	}
	go func() {
		if err := jobs.start(); err != nil {
			log.Fatalf("Error loading saved jobs: %v", err)
		}
	}()
	for i := 0; i < MaxSimultaneousJobs; i++ {
		go jobWorker()
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = defaultPort
	}
	startWebServer(port)
}
