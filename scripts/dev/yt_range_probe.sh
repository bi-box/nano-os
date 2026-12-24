#!/bin/sh
# Compare Range header formats on one ANDROID 20.x audio URL.
VID="${VID:-1u921CXaVI4}"
API="https://www.youtube.com/youtubei/v1/player?prettyPrint=false"
UA='com.google.android.youtube/20.10.38 (Linux; U; Android 15) gzip'
BODY='{"context":{"client":{"clientName":"ANDROID","clientVersion":"20.10.38","androidSdkVersion":35,"osName":"Android","hl":"en","gl":"US"}},"videoId":"'"$VID"'","contentCheckOk":true,"racyCheckOk":true}'

resp=$(printf '%s' "$BODY" | curl -sS -m 18 -X POST "$API" -H 'Content-Type: application/json' -H 'User-Agent: '"$UA" -H 'Accept-Encoding: identity' --data-binary @-)
echo "player=$(printf '%s' "$resp" | grep -o '"status":"[^"]*"' | head -1)"
u=$(printf '%s' "$resp" | sed 's/{"itag":/\n{"itag":/g' | grep '"itag":140,' | grep -o '"url":"https://[^"]*"' | head -1 | sed 's/^"url":"//; s/"$//' | sed 's/\\u0026/\&/g')
[ -z "$u" ] && { echo NO_URL; exit 1; }
echo "host=$(printf '%s' "$u" | cut -d/ -f3)"

t() {
  label="$1"; shift
  out=$(curl -sS -m 15 -o /dev/null -w '%{http_code} %{size_download} %{speed_download}' "$@" "$u")
  echo "$label -> $out"
}
for end in 1023 65535 262143 524287 1048575 2097151 4194303; do
  t "0-$end" -H "Range: bytes=0-$end" -H "User-Agent: $UA" -H 'Accept-Encoding: identity'
done
t "0-"       -H 'Range: bytes=0-' -H "User-Agent: $UA" -H 'Accept-Encoding: identity'
t "no-range" -H "User-Agent: $UA" -H 'Accept-Encoding: identity'
