# Gumroad Mediaconverter (GRMC)

A video conversion service that transforms video files into HLS streaming formats using FFmpeg.

## Endpoints

`/convert` and `/status` take `API_KEY` as the Basic-auth username. `API_KEY` can list several comma-separated keys, so a new key can be added before the old one is removed.

### POST /convert

Requires authentication. Enqueues an internal job to convert a video.
If `MAX_QUEUED_JOBS` jobs (1,000 by default) are already waiting, the request will be rejected with a 429 status code.

Pass an optional `video_url` (for example, a signed CloudFront URL) to download the source video over HTTPS instead of from `s3_video_uri`. Either one is required.

```shell
curl --basic -u $YOUR_API_KEY: -X POST $GRMC_SERVER/convert -H "Content-Type: application/json" -d '{ "id": "123456", "s3_video_uri": "s3://[......]", "s3_hls_dir_uri": "s3://[......]/hls/", "presets": ["hls_480p", "hls_720p"], "callback_url": "https://example.com/callback" }'

# HTTP 200 OK
# {"job_id":"f2fea87585"}
# or
# HTTP 429 Too Many Requests
```

### GET /status

Requires authentication. Returns the jobs currently being processed and the number waiting.

```shell
curl --basic -u $YOUR_API_KEY: -X GET $GRMC_SERVER/status

# HTTP 200 OK
# {"running_jobs":[{"JobID":"f2fea87585","Request":{"s3_video_uri":"s3://[......]","s3_hls_dir_uri":"s3://[......]/hls/","presets":["hls_480p","hls_720p"],"id":"123456","callback_url":"https://example.com/callback"},"Status":"processing","ErrorMsg":"","StartTime":"2024-10-11T08:44:45.09950379Z"}],"queued_jobs":0}
```

### GET /up

Returns 200 OK if the server is running and environment variables are set.

## Concurrency

- `MAX_SIMULTANEOUS_JOBS` jobs are worked on at once: downloading, converting or uploading.
- At most `ENCODE_SLOTS` of them convert at once (a quarter of the CPUs by default). Set `MAX_SIMULTANEOUS_JOBS` a little higher than `ENCODE_SLOTS`, so the next sources download while the slots are busy.
- Each conversion gets a share of the CPUs among the conversions running, between 4 and 32 threads.
- A job fails right away if `DATA_DIR` has less than `MIN_FREE_DISK_GB` (100 by default) free.

## Restarts

Every accepted job is saved under `DATA_DIR` (`/data` by default) until its callback is delivered, and source videos and HLS output are written there too. After a restart, jobs that hadn't finished start again from the beginning, and finished jobs get their callback sent again. Mount `DATA_DIR` from the host so it outlives the container. During a deploy, the new container accepts jobs right away but doesn't start any until the old one exits.

A job that has waited 20 hours is dropped without a callback. Gumroad sends a video to MediaConvert 24 hours after GRMC accepts it, and both write to the same S3 prefix.

## Development

You need to set a `.env` at the root of the project.

```shell
# Via docker
docker run -p 7454:7454 --env-file .env $(docker build -f Dockerfile . -q)

# Outside of docker
make && dotenv -f .env ./mediaconverter

# Tests
make test
```

## Deployment to production

- Assuming you're using kamal to deploy
- Assuming you have a `.env.production` at the root of the project
- `config/deploy.yml` must mount a host directory at `DATA_DIR`, for example `volumes: ["/var/lib/mediaconverter:/data"]`

```shell
# First time: dotenv -f ./.env.production kamal setup
dotenv -f ./.env.production kamal deploy
```

## License

Gumroad Mediaconverter is licensed under the [MIT License](LICENSE.md).
