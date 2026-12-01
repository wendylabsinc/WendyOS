#!/usr/bin/env bash
# Print a build directory on this self-hosted Mac's own disk that survives
# checkout cleanup, for incremental Swift/Xcode builds without a remote cache.
# Usage: mac-build-dir.sh JOB DEPENDENCY_HASH  (writes path=... to GITHUB_OUTPUT)
#
# The directory name covers what a stale build cannot detect itself: the ref
# (other branches never share main's directory), the Xcode build and the Swift
# dependency set. When any of them changes, the job gets a new empty directory
# and the job's older directories are deleted. Swift and Xcode rebuild changed
# sources themselves. Callers delete the directory after a failed build.
# Force a clean build: delete ~/Library/Caches/wendy-ci on the Mac.
set -euo pipefail
[[ $# == 2 && $1 =~ ^[a-z0-9-]+$ && -n $2 ]] || { echo 'usage: mac-build-dir.sh JOB DEPENDENCY_HASH' >&2; exit 2; }
root="$HOME/Library/Caches/wendy-ci/$1"
ref=$(printf '%s' "$GITHUB_REF" | shasum -a 256 | cut -c 1-12)
xcode=$(xcodebuild -version | awk '/Build version/ { print $3 }')
[[ -n $xcode ]] || { echo 'could not read the Xcode build version' >&2; exit 1; }
dir="$root/$ref-$xcode-${2:0:16}"
mkdir -p "$dir"
find "$root" -mindepth 1 -maxdepth 1 ! -path "$dir" -exec rm -rf -- {} +
echo "Build directory: $dir"
echo "path=$dir" >> "$GITHUB_OUTPUT"
