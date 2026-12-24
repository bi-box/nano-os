#!/bin/sh
# Verify ANDROID 20.10.38 plain URLs and Range throughput on the target box.
# Usage: ssh nano-dal 'sh -s' < scripts/dev/yt_probe3.sh
URL="https://www.youtube.com/youtubei/v1/player?prettyPrint=false"
UA='com.google.android.youtube/20.10.38 (Linux; U; Android 15) gzip'

player() {
  vid="$1"; ver="${2:-20.10.38}"; sdk="${3:-35}"
  body='{"context":{"client":{"clientName":"ANDROID","clientVersion":"'"$ver"'","androidSdkVersion":'"$sdk"',"osName":"Android","hl":"en","gl":"US"}},"videoId":"'"$vid"'","contentCheckOk":true,"racyCheckOk":true}'
  printf '%s' "$body" | curl -sS -m 18 -X POST "$URL" \
    -H 'Content-Type: application/json' \
    -H 'User-Agent: '"$UA" \
    --data-binary @-
}

echo "=== version / sdk matrix on 9RB3PYN8Vkg ==="
for spec in "20.10.38 35" "20.10.38 34" "20.10.38 30" "20.05.28 35" "19.45.4 35" "19.44.38 35" "20.10.38 36"; do
  set -- $spec
  out=$(player 9RB3PYN8Vkg "$1" "$2")
  status=$(printf '%s' "$out" | grep -o '"status":"[^"]*"' | head -1)
  reason=$(printf '%s' "$out" | grep -o '"reason":"[^"]*"' | head -1)
  plain=$(printf '%s' "$out" | grep -o '"url":"https://[^"]*googlevideo' | wc -l)
  echo "ANDROID $1 sdk=$2 -> $status $reason plain=$plain bytes=$(printf '%s' "$out" | wc -c)"
done

echo "=== multi-video check with ANDROID 20.10.38 sdk=35 ==="
for vid in 9RB3PYN8Vkg dQw4w9WgXcQ jNQXAC9IVRw 2vjPBrBU-TM; do
  out=$(player "$vid")
  status=$(printf '%s' "$out" | grep -o '"status":"[^"]*"' | head -1)
  reason=$(printf '%s' "$out" | grep -o '"reason":"[^"]*"' | head -1)
  plain=$(printf '%s' "$out" | grep -o '"url":"https://[^"]*googlevideo' | wc -l)
  cipher=$(printf '%s' "$out" | grep -o 'signatureCipher' | wc -l)
  echo "$vid -> $status $reason plain=$plain cipher=$cipher"
done

echo "=== Range throughput on 9RB3PYN8Vkg media URLs ==="
out=$(player 9RB3PYN8Vkg)
first=$(printf '%s' "$out" | grep -o '"url":"https://[^"]*googlevideo[^"]*"' | head -1 | sed 's/^"url":"//; s/"$//')
if [ -n "$first" ]; then
  echo "url_head=$(printf '%s' "$first" | cut -c1-90)..."
  curl -sS -m 20 -o /dev/null -w 'Range 0-1048575: http=%{http_code} size=%{size_download} speed=%{speed_download} B/s time=%{time_total}s\n' \
    -H 'Range: bytes=0-1048575' -H 'User-Agent: '"$UA" "$first"
  curl -sS -m 20 -o /dev/null -w 'Range 5242880-6291455: http=%{http_code} size=%{size_download} speed=%{speed_download} B/s time=%{time_total}s\n' \
    -H 'Range: bytes=5242880-6291455' -H 'User-Agent: '"$UA" "$first"
else
  echo "NO_MEDIA_URL"
fi
