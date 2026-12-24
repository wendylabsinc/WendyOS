#!/usr/bin/env bash
# Build the complete Android SDK for hosts that do not have a Wendy checkout.
set -euo pipefail
root="$(cd "$(dirname "$0")/../../.." && pwd)"
cd "$root/apps/android"
version="${1:-0.1.0-local}"
[[ $version =~ ^[0-9][A-Za-z0-9._-]*$ ]] || { echo "Expected a numeric version with optional suffix." >&2; exit 2; }
export WENDY_ANDROID_ABIS=arm64-v8a,x86_64
./gradlew --max-workers=4 publishAllPublicationsToBundleRepository "-PwendyVersion=$version"

# Ship only this version, even when the producer previously staged other builds.
stage="$(mktemp -d build/bundle.XXXXXX)"
trap 'rm -rf "$stage"' EXIT
for module in wendy-kit wendy-runtime wendy-services wendy-playback wendy-host wendy-ui wendy-sites wendy-vpn; do
    folder="repository/dev/wendy/$module/$version"
    mkdir -p "$stage/$folder"
    cp "build/wendy/$folder/$module-$version".{aar,module,pom} "$stage/$folder/"
done
mkdir -p "$stage/testdata"
cp -R "$root/sdk/testdata/video" "$stage/testdata/"
cp "$root/LICENSE" "$stage/"
cp -R "$root/go/android/app/src/main/assets/Notices" "$stage/"
printf 'version=%s\nrevision=%s\nabis=arm64-v8a,x86_64\n' "$version" "$(git rev-parse HEAD)" > "$stage/sdk.properties"
(
    cd "$stage"
    find . -type f ! -name SHA256SUMS | LC_ALL=C sort | while IFS= read -r file; do
        shasum -a 256 "$file"
    done > SHA256SUMS
    zip -q -r bundle.zip repository testdata Notices LICENSE sdk.properties SHA256SUMS
)
dest="build/wendy-android-$version.zip"
mv "$stage/bundle.zip" "$dest"
shasum -a 256 "$dest"
