#!/bin/sh
# Builds the marker app without Gradle: build.sh OUT.apk
# Needs ANDROID_HOME (default ~/Library/Android/sdk) with one platform and one build-tools, and a JDK.
set -eu
out=$1
here=$(cd "$(dirname "$0")" && pwd)
sdk=${ANDROID_HOME:-$HOME/Library/Android/sdk}
tools=$(ls -d "$sdk"/build-tools/* | sort -V | tail -1)
jar=$(ls "$sdk"/platforms/*/android.jar | sort -V | tail -1)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/classes" "$tmp/dex"
javac -nowarn --release 11 -cp "$jar" -d "$tmp/classes" "$here/Marker.java"
"$tools/d8" --release --min-api 28 --lib "$jar" --output "$tmp/dex" $(find "$tmp/classes" -name '*.class')
"$tools/aapt2" link -o "$tmp/marker.apk" --manifest "$here/AndroidManifest.xml" -I "$jar"
(cd "$tmp/dex" && zip -q "$tmp/marker.apk" classes.dex)
"$tools/zipalign" -f 4 "$tmp/marker.apk" "$tmp/aligned.apk"
keytool -genkeypair -keystore "$tmp/key" -storepass marker -alias m -keyalg RSA -validity 30 -dname CN=marker >/dev/null 2>&1
"$tools/apksigner" sign --ks "$tmp/key" --ks-pass pass:marker --out "$out" "$tmp/aligned.apk"
rm -f "$out.idsig"
