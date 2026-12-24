#!/bin/sh
# Probe youtube media URL status with different headers on the target box.
# Usage: VID=1u921CXaVI4 ssh nano-dal 'sh -s' < scripts/dev/yt_media_probe.sh
VID="${VID:-1u921CXaVI4}"
API="https://www.youtube.com/youtubei/v1/player?prettyPrint=false"
UA='com.google.android.youtube/20.10.38 (Linux; U; Android 15) gzip'
BODY='{"context":{"client":{"clientName":"ANDROID","clientVersion":"20.10.38","androidSdkVersion":35,"osName":"Android","hl":"en","gl":"US"}},"videoId":"'"$VID"'","contentCheckOk":true,"racyCheckOk":true}'

resp=$(printf '%s' "$BODY" | curl -sS -m 18 -X POST "$API" -H 'Content-Type: application/json' -H 'User-Agent: '"$UA" -H 'Accept-Encoding: identity' --data-binary @-)
echo "player_status=$(printf '%s' "$resp" | grep -o '"status":"[^"]*"' | head -1)"

get_url() {
  itag="$1"
  printf '%s' "$resp" | sed 's/{"itag":/\n{"itag":/g' | grep '"itag":'"$itag"',' | grep -o '"url":"https://[^"]*"' | head -1 | sed 's/^"url":"//; s/"$//' | sed 's/\\u0026/\&/g'
}

test_url() {
  label="$1"; u="$2"
  if [ -z "$u" ]; then echo "$label -> NO_URL"; return; fi
  code=$(curl -sS -m 15 -o /dev/null -r 0-2047 -w '%{http_code} %{size_download} %{speed_download}' "$@" "$u")
  echo "$label -> $code"
}

for itag in 140 137 136; do
  u=$(get_url "$itag")
  echo "=== itag=$itag host=$(printf '%s' "$u" | cut -d/ -f3) u_len=${#u} ==="
  test_url "default" "$u"
  test_url "ua" "$u" -H 'User-Agent: '"$UA"
  test_url "ua+identity" "$u" -H 'User-Agent: '"$UA" -H 'Accept-Encoding: identity'
  test_url "ua+accept" "$u" -H 'User-Agent: '"$UA" -H 'Accept: */*'
  test_url "identity-only" "$u" -H 'Accept-Encoding: identity'
done
