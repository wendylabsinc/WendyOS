#!/usr/bin/env bash
# Print a build directory on this self-hosted Mac's own disk that survives
# checkout cleanup, for incremental Swift/Xcode builds without a remote cache.
# Usage: mac-build-dir.sh JOB DEPENDENCY_HASH  (writes path=... to GITHUB_OUTPUT)
#
# Each ref has its own folder, and a run only ever deletes inside its own ref's
# folder. Within it, the directory name covers what a stale build cannot detect
# itself: the Xcode build and the Swift dependency set. When either changes, the
# job gets a new empty directory and that ref's older ones are deleted. Swift
# and Xcode rebuild changed sources themselves. Callers delete the directory
# after a failed build. Another ref's unmodified workflow never touches main's
# folder; a modified workflow runs arbitrary code on the Mac and could, as with
# any persistent runner. Force a clean build: delete ~/Library/Caches/wendy-ci
# on the Mac (also how other refs' folders are reclaimed).
set -euo pipefail
[[ $# == 2 && $1 =~ ^[a-z0-9-]+$ && -n $2 ]] || { echo 'usage: mac-build-dir.sh JOB DEPENDENCY_HASH' >&2; exit 2; }
ref=$(printf '%s' "$GITHUB_REF" | shasum -a 256 | cut -c 1-12)
# Per runner instance: several instances on one Mac never share a build folder.
root="$HOME/Library/Caches/wendy-ci/$RUNNER_NAME/$1/$ref"
xcode=$(xcodebuild -version | awk '/Build version/ { print $3 }')
[[ -n $xcode ]] || { echo 'could not read the Xcode build version' >&2; exit 1; }
dir="$root/$xcode-${2:0:16}"
mkdir -p "$dir"
find "$root" -mindepth 1 -maxdepth 1 ! -path "$dir" -exec rm -rf -- {} +
echo "Build directory: $dir"
echo "path=$dir" >> "$GITHUB_OUTPUT"
