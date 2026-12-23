#!/bin/sh
set -eu
root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
state=${1:-/tmp/wendy-house-demo}
case "$state" in /*) ;; *) echo 'state directory must be absolute' >&2; exit 1 ;; esac
case "$state/" in "$root/"*) echo 'keep demo state outside the repository' >&2; exit 1 ;; esac
mkdir -p "$state/bin"
cd "$root"
go build -trimpath -o "$state/bin/house-agent" ./go/simulator/house-agent
go run ./go/apps/learning/schema > "$state/recording.desc"
cd Examples/AutonomousHouse
exec uv run --python 3.12 --with mujoco==3.3.7 --with quickjs==1.19.4 --with-requirements ../../go/apps/learning/requirements.txt python -m house.launch --agent "$state/bin/house-agent" --state-dir "$state"
