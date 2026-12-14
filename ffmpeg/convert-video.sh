#!/bin/bash

set -e
set -o pipefail

# Ensure required arguments are set
if [[ -z "$input_video" ]] || [[ -z "$output_dir" ]]; then
    echo "Error: input_video and output_dir are required."
    exit 1
fi

# Each requested rendition as height:max video kbps:CRF, smallest first, the order index.m3u8 lists them in.
# Without a CRF, the rendition is encoded at its max bitrate. 1080p spends only what the picture needs, up to
# its max; at 480p and 720p, CRF 23 would spend more than the max bitrate does today.
renditions=()
[[ "$hls_480p" == "1" ]] && renditions+=("480:700:")
[[ "$hls_720p" == "1" ]] && renditions+=("720:1000:")
[[ "$hls_1080p" == "1" ]] && renditions+=("1080:4000:23")

if [[ ${#renditions[@]} -eq 0 ]]; then
    echo "Error: At least one of hls_480p, hls_720p, or hls_1080p must be set to 1."
    exit 1
fi

# Create the output directory if it doesn't exist
mkdir -p "$output_dir"

complete_master_playlist() {
  height="$1"

  # Extract current bandwidth from the master playlist
  # Anchored on ":" so it can't match AVERAGE-BANDWIDTH
  current_bandwidth=$(sed -n 's/.*:BANDWIDTH=\([0-9]*\).*/\1/p' "$output_dir/master_${height}p.m3u8" | head -1)
  if [[ -z "$current_bandwidth" ]]; then
    echo "Failed to extract bandwidth"
    return 1
  fi

  # ffmpeg doesn't write FRAME-RATE, so read it from the rendition's first segment
  frame_rate=$(ffprobe -v error -probesize 20M -analyzeduration 20M -select_streams v:0 -show_entries stream=avg_frame_rate -of csv=p=0 "$output_dir/index_${height}p_00000.ts" | head -1 | awk -F/ '$2 > 0 { printf "%.3f", $1 / $2 }')
  attributes=""
  if [[ -n "$frame_rate" ]]; then
    attributes=",FRAME-RATE=$frame_rate"
  fi

  # ffmpeg 8 writes a measured AVERAGE-BANDWIDTH; older versions get an estimate of 75% of peak
  if ! grep -q 'AVERAGE-BANDWIDTH=' "$output_dir/master_${height}p.m3u8"; then
    attributes=",AVERAGE-BANDWIDTH=$(($current_bandwidth * 75 / 100))$attributes"
  fi

  # Update master playlist with the new average bandwidth and frame rate
  if [[ "$(uname)" == "Darwin" ]]; then
    sed -i "" "s/\(:BANDWIDTH=$current_bandwidth\)/\1$attributes/" "$output_dir/master_${height}p.m3u8"
  else
    sed -i "s/\(:BANDWIDTH=$current_bandwidth\)/\1$attributes/" "$output_dir/master_${height}p.m3u8"
  fi

  if [ $? -ne 0 ]; then
    echo "Error updating master playlist"
    return 1
  fi
}

# One ffmpeg decodes the source once and encodes every rendition from it.
filter="[0:V:0]split=${#renditions[@]}"
for i in "${!renditions[@]}"; do
  filter+="[split$i]"
done
# A rendition's size applies to the source's short side, so a portrait video isn't shrunk to fit a landscape
# height, and a source smaller than the rendition isn't upscaled.
for i in "${!renditions[@]}"; do
  size=${renditions[i]%%:*}
  filter+=";[split$i]scale=w='if(gte(iw,ih),-2,trunc(min($size,iw)/2)*2)':h='if(gte(iw,ih),trunc(min($size,ih)/2)*2,-2)'[video$i]"
done

# GRMC sets threads from how many encodes are running. Without it, ffmpeg sizes everything to the whole machine.
input_threads=()
if [[ -n "$threads" ]]; then
  # Decoding and scaling gain little past 16 threads.
  input_threads=(-threads "$(( threads < 16 ? threads : 16 ))" -filter_complex_threads "$(( threads < 16 ? threads : 16 ))")
fi

args=(-hide_banner -nostats -nostdin -y "${input_threads[@]}" -i "$input_video" -filter_complex "$filter")
for i in "${!renditions[@]}"; do
  IFS=: read -r height kbps crf <<< "${renditions[i]}"
  encoder_threads=()
  if [[ -n "$threads" ]]; then
    # x264's own limit when it picks threads: 2 rows of 16 pixels per thread
    row_limit=$(( (height + 15) / 16 / 2 ))
    encoder_threads=(-threads "$(( threads < row_limit ? threads : row_limit ))")
  fi
  if [[ -n "$crf" ]]; then
    rate=(-crf "$crf" -maxrate "${kbps}k" -bufsize "$((kbps * 2))k")
  else
    rate=(-b:v "${kbps}k" -maxrate "${kbps}k" -bufsize "${kbps}k")
  fi
  args+=(
    -map "[video$i]" -map "0:a:0?"
    -c:v libx264
    "${encoder_threads[@]}"
    "${rate[@]}"
    -pix_fmt yuv420p
    -force_key_frames "expr:gte(t,n_forced*2)"
    -g 60
    -keyint_min 60
    -sc_threshold 0
    -refs 3
    -profile:v main
    -x264-params "aq-mode=2:qpmin=0:qpmax=51:me=umh:subme=7:bframes=0"
    -fpsmax 30
    -c:a aac
    -b:a 128k
    -ac 2
    -ar 44100
    -f hls
    -hls_time 9
    -hls_list_size 0
    -hls_segment_type mpegts
    -master_pl_name "master_${height}p.m3u8"
    -hls_segment_filename "$output_dir/index_${height}p_%05d.ts"
    "$output_dir/index_${height}p.m3u8"
  )
done

echo "Encoding ${renditions[*]}..."
ffmpeg "${args[@]}"

# Write the combined master playlist to index.m3u8 in the output directory
master_playlist_content="#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-INDEPENDENT-SEGMENTS"
for rendition in "${renditions[@]}"; do
  height=${rendition%%:*}
  complete_master_playlist "$height"
  master_playlist_content+="\n$(tail -n 3 "$output_dir/master_${height}p.m3u8")"
done
echo -e "$master_playlist_content" > "$output_dir/index.m3u8"

echo "Master playlist created at $output_dir/index.m3u8"
