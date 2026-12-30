#!/bin/bash
# Package one static Swift module and any native inputs for one Apple platform.
framework() {
    local out=$1 sdk=$2 name=$3
    shift 3
    local arch=arm64-apple-ios platform=iPhoneOS version=18.0
    if [[ "$sdk" == macosx ]]; then
        arch=arm64-apple-macos
        platform=MacOSX
        version=15.0
    elif [[ "$sdk" == iphonesimulator ]]; then
        arch+=-simulator
        platform=iPhoneSimulator
    fi
    local path="$out/$name.framework"
    local module="$path/Modules/$name.swiftmodule"
    mkdir -p "$module"
    xcrun libtool -static -no_warning_for_no_symbols -o "$path/$name" "$out/$name.o" "$@"
    # A host SDK default can silently raise the OS requirement of a C object.
    xcrun otool -l "$path/$name" | awk -v limit="$version" -v module="$name" '
        $1 == "minos" && $2 + 0 > limit + 0 {
            print module " requires OS " $2 ", expected at most " limit > "/dev/stderr"
            failed = 1
        }
        END { exit failed }
    '
    mv "$out/$name.swiftinterface" "$module/$arch.swiftinterface"
    mv "$out/$name.swiftdoc" "$module/$arch.swiftdoc"
    cat > "$path/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
    <key>CFBundleIdentifier</key><string>dev.wendy.sdk.$name</string>
    <key>CFBundleExecutable</key><string>$name</string>
    <key>CFBundleName</key><string>$name</string>
    <key>CFBundlePackageType</key><string>FMWK</string>
    <key>CFBundleVersion</key><string>1</string>
    <key>CFBundleShortVersionString</key><string>1.0</string>
    <key>CFBundleSupportedPlatforms</key><array><string>$platform</string></array>
    <key>MinimumOSVersion</key><string>$version</string>
</dict></plist>
PLIST
    if [[ "$sdk" == macosx ]]; then
        # macOS requires versioned bundles even for a static framework.
        (
            cd "$path"
            mkdir -p Versions/A/Resources
            mv Info.plist Versions/A/Resources/
            mv "$name" Modules Versions/A/
            ln -s A Versions/Current
            for item in Modules Resources "$name"; do ln -s "Versions/Current/$item" "$item"; done
        )
    fi
}
