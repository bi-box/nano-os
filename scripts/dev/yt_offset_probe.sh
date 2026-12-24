#!/bin/sh
# Test 1 MiB closed ranges at successive offsets on one ANDROID 20.x video URL.
VID="${VID:-1u921CXaVI4}"
API="https://www.youtube.com/youtubei/v1/player?prettyPrint=false"
UA='com.google.android.youtube/20.10.38 (Linux; U; Android 15) gzip'
BODY='{"context":{"client":{"clientName":"ANDROID","clientVersion":"20.10.38","androidSdkVersion":35,"osName":"Android","hl":"en","gl":"US"}},"videoId":"'"$VID"'","contentCheckOk":true,"racyCheckOk":true}'

resp=$(printf '%s' "$BODY" | curl -sS -m 18 -X POST "$API" -H 'Content-Type: application/json' -H 'User-Agent: '"$UA" -H 'Accept-Encoding: identity' --data-binary @-)
echo "player=$(printf '%s' "$resp" | grep -o '"status":"[^"]*"' | head -1)"
u=$(printf '%s' "$resp" | sed 's/{"itag":/\n{"itag":/g' | grep '"itag":136,' | grep -o '"url":"https://[^"]*"' | head -1 | sed 's/^"url":"//; s/"$//' | sed 's/\\u0026/\&/g')
[ -z "$u" ] && { echo NO_URL; exit 1; }
echo "host=$(printf '%s' "$u" | cut -d/ -f3)"
echo "clen=$(printf '%s' "$u" | grep -o 'clen=[0-9]*' | head -1)"

for start in 0 1048576 2097152 4194304 5242880 6291456 7340032 8388608; do
  end=$((start + 1048575))
  out=$(curl -sSL -m 15 -o /dev/null -w '%{http_code} %{size_download} %{url_effective}' -H "Range: bytes=$start-$end" -H "User-Agent: $UA" -H 'Accept-Encoding: identity' "$u" | cut -c1-120)
  echo "$start-$end -> $out"
done
