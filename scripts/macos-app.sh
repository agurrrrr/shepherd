#!/bin/sh
# Wraps a macOS binary in Shepherd.app, so that Finder starts it without a
# Terminal window. Usage: macos-app.sh <binary> <version> <output directory>
set -eu
binary=$1 version=$2 out=$3
app="$out/Shepherd.app/Contents"
mkdir -p "$app/MacOS" "$app/Resources"
cp "$binary" "$app/MacOS/shepherd"
chmod 755 "$app/MacOS/shepherd"

python3 - "$(dirname "$0")/../web/static/icon-512.png" "$app/Resources/icon.icns" <<'PY'
import struct, sys
png = open(sys.argv[1], "rb").read()
open(sys.argv[2], "wb").write(
    b"icns" + struct.pack(">I", 16 + len(png)) + b"ic09" + struct.pack(">I", 8 + len(png)) + png)
PY

cat > "$app/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleName</key><string>Shepherd</string>
<key>CFBundleIdentifier</key><string>io.github.agurrrrr.shepherd</string>
<key>CFBundleExecutable</key><string>shepherd</string>
<key>CFBundleIconFile</key><string>icon</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleShortVersionString</key><string>${version}</string>
<key>LSUIElement</key><true/>
</dict></plist>
EOF
