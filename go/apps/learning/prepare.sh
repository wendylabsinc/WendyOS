#!/bin/sh
set -eu
root=$(CDPATH= cd -- "$(dirname -- "$0")/../../.." && pwd)
stage=${1:?usage: prepare.sh /absolute/staging-directory}
case "$stage" in /*) ;; *) echo 'staging directory must be absolute' >&2; exit 1 ;; esac
case "$stage/" in "$root/"*) echo 'keep generated descriptors and staging outside the repository' >&2; exit 1 ;; esac
mkdir -p "$stage/wendy_learning" "$stage/tests"
cd "$root"
cp go/apps/learning/Dockerfile go/apps/learning/requirements.lock go/apps/learning/wendy.json "$stage/"
cp go/apps/learning/wendy_learning/*.py "$stage/wendy_learning/"
cp go/apps/learning/tests/*.py "$stage/tests/"
go run ./go/apps/learning/schema > "$stage/wendy_learning/recording.desc"
