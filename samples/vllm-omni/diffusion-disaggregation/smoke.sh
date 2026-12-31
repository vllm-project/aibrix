#!/usr/bin/env bash
# Generate a short video and check that all requested frames decode.
set -euo pipefail

base_url=${1:?Usage: bash smoke.sh BASE_URL OUTPUT.mp4}
output=${2:?Missing output path}
tmp=$(mktemp "${output}.XXXXXX")
trap 'rm -f "$tmp"' EXIT
curl --silent --show-error --fail --max-time 600 \
    -H "${AIBRIX_API_KEY:+Authorization: Bearer $AIBRIX_API_KEY}" "${base_url%/}/v1/videos/sync" \
    -H 'model: wan-t2v' -F model=wan-t2v \
    -F 'prompt=A red sailboat glides across a blue mountain lake in morning sunlight.' \
    -F width=320 -F height=192 -F num_frames=17 -F fps=8 \
    -F num_inference_steps=6 -F guidance_scale=5 -F seed=42 \
    -o "$tmp" -w 'HTTP %{http_code} in %{time_total}s\n'

frames=$(ffprobe -v error -select_streams v:0 -count_frames \
    -show_entries stream=nb_read_frames -of csv=p=0 "$tmp")
if [[ "$frames" != 17 ]]; then
    echo "Expected 17 decoded video frames, got $frames" >&2
    exit 1
fi
mv "$tmp" "$output"
echo "Saved $output ($frames frames)"
