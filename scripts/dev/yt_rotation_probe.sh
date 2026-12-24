#!/bin/sh
# Verify whether fresh player responses yield independent 5 MiB URL quotas.
VID="${VID:-1u921CXaVI4}"
API="https://www.youtube.com/youtubei/v1/player?prettyPrint=false"
UA='com.google.android.youtube/20.10.38 (Linux; U; Android 15) gzip'
BODY='{"context":{"client":{"clientName":"ANDROID","clientVersion":"20.10.38","androidSdkVersion":35,"osName":"Android","hl":"en","gl":"US"}},"videoId":"'"$VID"'","contentCheckOk":true,"racyCheckOk":true}'

url() {
  for a in 1 2 3 4 5; do
    resp=$(printf '%s' "$BODY" | curl -sS -m 18 -X POST "$API" -H 'Content-Type: application/json' -H 'User-Agent: '"$UA" -H 'Accept-Encoding: identity' --data-binary @-)
    [ "$(printf '%s' "$resp" | grep -o '"status":"[^"]*"' | head -1)" = '"status":"OK"' ] || { sleep 0.4; continue; }
    printf '%s' "$resp" | sed 's/{"itag":/\n{"itag":/g' | grep '"itag":136,' | grep -o '"url":"https://[^"]*"' | head -1 | sed 's/^"url":"//; s/"$//' | sed 's/\\u0026/\&/g'
    return 0
  done
  echo ""
}

u1=$(url); u2=$(url); u3=$(url)
echo "u1=$(printf '%s' "$u1" | grep -o 'ei=[^&]*') len=${#u1}"
echo "u2=$(printf '%s' "$u2" | grep -o 'ei=[^&]*') len=${#u2}"
echo "u3=$(printf '%s' "$u3" | grep -o 'ei=[^&]*') len=${#u3}"
[ -z "$u1" ] || [ -z "$u2" ] && { echo MISSING_URL; exit 1; }

t() {
  label="$1"; u="$2"; start="$3"; end="$4"
  out=$(curl -sSL -m 20 -o /dev/null -w '%{http_code} %{size_download}' -H "Range: bytes=$start-$end" -H "User-Agent: $UA" -H 'Accept-Encoding: identity' "$u")
  echo "$label -> $out"
}
t "u1 0-1048575" "$u1" 0 1048575
t "u1 5242880-6291455" "$u1" 5242880 6291455
t "u2 5242880-6291455" "$u2" 5242880 6291455
t "u2 6291456-7340031" "$u2" 6291456 7340031
t "u3 7340032-8388607" "$u3" 7340032 8388607
