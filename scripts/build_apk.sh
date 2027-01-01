#!/usr/bin/env bash
# Zero-Gradle pure Android SDK APK builder for NanoOS (runs natively on GitHub Actions ubuntu-latest).
# Bundles the static arm64 Go binary as lib/arm64-v8a/libnano.so (W^X compliant on Android 10-15+).
#
# Usage:
#   bash scripts/build_apk.sh [output-apk-path] [version-name]
set -euo pipefail

OUT_APK="${1:-build/dist/NanoOS-android-arm64.apk}"
VER_NAME="${2:-0.4.19}"
VER_CODE="$(echo "$VER_NAME" | awk -F. '{printf "%d", ($1*10000)+($2*100)+$3}')"

SDK="${ANDROID_HOME:-${ANDROID_SDK_ROOT:-/usr/local/lib/android/sdk}}"
if [ ! -d "$SDK" ]; then
  echo "error: ANDROID_HOME not found ($SDK)" >&2
  exit 1
fi

BT="$(find "$SDK/build-tools" -mindepth 1 -maxdepth 1 -type d 2>/dev/null | sort -V | tail -n 1)"
PLAT_JAR="$(find "$SDK/platforms" -maxdepth 2 -name 'android.jar' 2>/dev/null | sort -V | tail -n 1)"
if [ -z "$BT" ] || [ -z "$PLAT_JAR" ]; then
  echo "error: Android build-tools or platform android.jar missing under $SDK" >&2
  exit 1
fi
echo "[apk] SDK=$SDK  build-tools=$(basename "$BT")  platform=$(basename "$(dirname "$PLAT_JAR")")"

STAGE="build/apk-stage"
rm -rf "$STAGE"
mkdir -p "$STAGE/res-flat" "$STAGE/gen" "$STAGE/classes" "$STAGE/dex" "$STAGE/pkg/lib/arm64-v8a" "$(dirname "$OUT_APK")"

# 1. Build static ARM64 Go binary (reuse already-compiled linux/arm64 binary if present).
if [ -f "build/nano-full-linux-arm64" ]; then
  cp "build/nano-full-linux-arm64" "$STAGE/pkg/lib/arm64-v8a/libnano.so"
elif [ -f "build/nano-linux-arm64" ]; then
  cp "build/nano-linux-arm64" "$STAGE/pkg/lib/arm64-v8a/libnano.so"
else
  echo "[apk] cross-compiling linux/arm64 Go engine -> libnano.so..."
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false -ldflags="-s -w -buildid=" \
    -o "$STAGE/pkg/lib/arm64-v8a/libnano.so" ./cmd/nano
fi
chmod 755 "$STAGE/pkg/lib/arm64-v8a/libnano.so"

# 2. Patch versionName / versionCode cleanly into staged AndroidManifest.xml.
sed -e "s/android:versionName=\"[^\"]*\"/android:versionName=\"$VER_NAME\"/" \
    -e "s/android:versionCode=\"[^\"]*\"/android:versionCode=\"$VER_CODE\"/" \
    android/AndroidManifest.xml > "$STAGE/AndroidManifest.xml"

# 3. Compile resources & link base APK + R.java via aapt2.
"$BT/aapt2" compile --dir android/res -o "$STAGE/res-flat/res.zip"
"$BT/aapt2" link \
  -I "$PLAT_JAR" \
  --manifest "$STAGE/AndroidManifest.xml" \
  --java "$STAGE/gen" \
  -o "$STAGE/base.apk" \
  "$STAGE/res-flat/res.zip"

# 4. Compile Java sources + generated R.java (JDK 11 bytecode).
javac --release 11 -cp "$PLAT_JAR" -d "$STAGE/classes" \
  "$STAGE/gen/io/nanoos/app/R.java" \
  android/src/io/nanoos/app/NanoService.java \
  android/src/io/nanoos/app/MainActivity.java

# 5. Convert JVM bytecode -> Android DEX via d8.
find "$STAGE/classes" -name '*.class' -print0 | xargs -0 "$BT/d8" --min-api 24 --lib "$PLAT_JAR" --output "$STAGE/dex"

# 6. Merge base APK + classes.dex + lib/arm64-v8a/libnano.so (store .so uncompressed or aligned; extractNativeLibs=true supports deflated for tiny 4.4 MiB APK!).
cp "$STAGE/base.apk" "$STAGE/unsigned.apk"
cp "$STAGE/dex/classes.dex" "$STAGE/pkg/classes.dex"
(
  cd "$STAGE/pkg"
  zip -q -9 -u "../unsigned.apk" classes.dex lib/arm64-v8a/libnano.so
)

# 7. Align APK on 4-byte boundaries.
"$BT/zipalign" -p -f 4 "$STAGE/unsigned.apk" "$STAGE/aligned.apk"

# 8. Sign APK (uses ANDROID_KEYSTORE_B64 secret if provided, otherwise generates clean release cert).
KS="$STAGE/release.jks"
KS_PASS="${ANDROID_KEYSTORE_PASS:-nanoos2026}"
KEY_ALIAS="${ANDROID_KEY_ALIAS:-nanoos}"
if [ -n "${ANDROID_KEYSTORE_B64:-}" ]; then
  echo "$ANDROID_KEYSTORE_B64" | base64 -d > "$KS"
else
  keytool -genkeypair -v -keystore "$KS" -storepass "$KS_PASS" -keypass "$KS_PASS" \
    -alias "$KEY_ALIAS" -keyalg RSA -keysize 2048 -validity 10000 \
    -dname "CN=NanoOS, OU=NanoEngine, O=NanoOS, L=Internet, S=Net, C=CN" >/dev/null 2>&1
fi

"$BT/apksigner" sign \
  --ks "$KS" \
  --ks-pass "pass:$KS_PASS" \
  --key-pass "pass:$KS_PASS" \
  --ks-key-alias "$KEY_ALIAS" \
  --out "$OUT_APK" \
  "$STAGE/aligned.apk"

# 9. Strictly verify APK signature before publishing.
"$BT/apksigner" verify --verbose "$OUT_APK"
ls -lh "$OUT_APK"
rm -rf "$STAGE"
