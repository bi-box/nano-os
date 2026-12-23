#!/bin/sh
# Probe YouTube Innertube client profiles from the target box to find plain-URL fallbacks.
# Usage: ssh nano-dal 'sh -s' < scripts/dev/yt_probe.sh
VID="${VID:-dQw4w9WgXcQ}"
URL="https://www.youtube.com/youtubei/v1/player?prettyPrint=false"

probe() {
  name="$1"; ver="$2"; sdk="$3"; extra="$4"
  if [ -n "$sdk" ]; then
    body='{"context":{"client":{"clientName":"'"$name"'","clientVersion":"'"$ver"'","androidSdkVersion":'"$sdk"',"osName":"Android","hl":"en","gl":"US"}},"videoId":"'"$VID"'","contentCheckOk":true,"racyCheckOk":true}'
  else
    body='{"context":{"client":{"clientName":"'"$name"'","clientVersion":"'"$ver"'"'"$extra"',"hl":"en","gl":"US"}},"videoId":"'"$VID"'","contentCheckOk":true,"racyCheckOk":true}'
  fi
  out=$(printf '%s' "$body" | curl -sS -m 15 -X POST "$URL" \
    -H 'Content-Type: application/json' \
    -H 'User-Agent: com.google.android.apps.youtube.vr.oculus/1.60.19 (Linux; U; Android 11) gzip' \
    --data-binary @- 2>&1)
  status=$(printf '%s' "$out" | grep -o '"status":"[^"]*"' | head -1)
  reason=$(printf '%s' "$out" | grep -o '"reason":"[^"]*"' | head -1)
  plain=$(printf '%s' "$out" | grep -o '"url":"https' | wc -l)
  cipher=$(printf '%s' "$out" | grep -o 'signatureCipher' | wc -l)
  bytes=$(printf '%s' "$out" | wc -c)
  echo "$name $ver sdk=$sdk -> $status $reason plain=$plain cipher=$cipher bytes=$bytes"
}

probe ANDROID_VR 1.60.19 30
probe ANDROID_VR 1.60.19 32
probe ANDROID 19.09.37 30
probe ANDROID 19.44.38 34
probe IOS 19.45.4 "" ',"deviceMake":"Apple","deviceModel":"iPhone16,2","osName":"iPhone","osVersion":"18.1.0.22B83"'
probe TVHTML5_SIMPLY_EMBEDDED_PLAYER 2.0 "" ',"clientScreen":"EMBED"'
probe MWEB 2.20241202.07.00 ""
probe WEB 2.20241202.07.00 ""
probe TVHTML5 7.20241201.18.00 ""
