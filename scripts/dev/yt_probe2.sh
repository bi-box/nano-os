#!/bin/sh
# Extended YouTube Innertube client probe from the target box.
# Usage: VID=9RB3PYN8Vkg ssh nano-dal 'sh -s' < scripts/dev/yt_probe2.sh
VID="${VID:-9RB3PYN8Vkg}"
URL="https://www.youtube.com/youtubei/v1/player?prettyPrint=false"
VR_UA='com.google.android.apps.youtube.vr.oculus/1.60.19 (Linux; U; Android 11) gzip'
ANDROID_UA='com.google.android.youtube/19.44.38 (Linux; U; Android 14) gzip'
IOS_UA='com.google.ios.youtube/19.45.4 (iPhone16,2; U; CPU iOS 18_1_0 like Mac OS X;)'
WEB_UA='Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36'

probe() {
  name="$1"; ver="$2"; extra="$3"; ua="$4"
  body='{"context":{"client":{"clientName":"'"$name"'","clientVersion":"'"$ver"'"'"$extra"',"hl":"en","gl":"US"}},"videoId":"'"$VID"'","contentCheckOk":true,"racyCheckOk":true}'
  out=$(printf '%s' "$body" | curl -sS -m 18 -X POST "$URL" \
    -H 'Content-Type: application/json' \
    -H 'User-Agent: '"$ua" \
    --data-binary @- 2>&1)
  status=$(printf '%s' "$out" | grep -o '"status":"[^"]*"' | head -1)
  reason=$(printf '%s' "$out" | grep -o '"reason":"[^"]*"' | head -1)
  plain=$(printf '%s' "$out" | grep -o '"url":"https://[^"]*googlevideo' | wc -l)
  cipher=$(printf '%s' "$out" | grep -o 'signatureCipher' | wc -l)
  vd=$(printf '%s' "$out" | grep -o '"videoDetails"' | wc -l)
  bytes=$(printf '%s' "$out" | wc -c)
  echo "$name $ver -> $status $reason plain=$plain cipher=$cipher vd=$vd bytes=$bytes"
}

echo "=== VID=$VID ==="
probe ANDROID_VR 1.60.19 ',"androidSdkVersion":30,"osName":"Android"' "$VR_UA"
probe ANDROID_VR 1.63.10 ',"androidSdkVersion":30,"osName":"Android"' "$VR_UA"
probe ANDROID_VR 1.65.10 ',"androidSdkVersion":30,"osName":"Android"' "$VR_UA"
probe ANDROID 19.09.37 ',"androidSdkVersion":30,"osName":"Android"' "$ANDROID_UA"
probe ANDROID 19.44.38 ',"androidSdkVersion":34,"osName":"Android"' "$ANDROID_UA"
probe ANDROID 20.10.38 ',"androidSdkVersion":35,"osName":"Android"' "$ANDROID_UA"
probe ANDROID_TESTSUITE 1.9 ',"androidSdkVersion":30,"osName":"Android"' "$ANDROID_UA"
probe ANDROID_EMBEDDED_PLAYER 19.44.38 ',"androidSdkVersion":34,"osName":"Android","clientScreen":"EMBED"' "$ANDROID_UA"
probe IOS 19.45.4 ',"deviceMake":"Apple","deviceModel":"iPhone16,2","osName":"iPhone","osVersion":"18.1.0.22B83"' "$IOS_UA"
probe IOS_EMBEDDED_PLAYER 19.45.4 ',"deviceMake":"Apple","deviceModel":"iPhone16,2","osName":"iPhone","osVersion":"18.1.0.22B83","clientScreen":"EMBED"' "$IOS_UA"
probe TVHTML5 7.20241201.18.00 '' "$WEB_UA"
probe TVHTML5_SIMPLY_EMBEDDED_PLAYER 2.0 ',"clientScreen":"EMBED"' "$WEB_UA"
probe WEB_EMBEDDED_PLAYER 1.20241202.01.00 ',"clientScreen":"EMBED"' "$WEB_UA"
probe MWEB 2.20241202.07.00 '' "$WEB_UA"
probe WEB 2.20241202.07.00 '' "$WEB_UA"
probe WEB_CREATOR 1.20241202.01.00 '' "$WEB_UA"
