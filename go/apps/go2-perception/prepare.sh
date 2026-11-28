#!/bin/sh
set -eu
app=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
out=${1:?Usage: prepare.sh /absolute/output-directory}
mkdir "$out"
cp "$app/Dockerfile" "$app/server.py" "$app/wendy.json" "$out/"
cp "$app/../../world/simlab/go2_scene/perception_models.py" "$app/../../world/simlab/go2_scene/requirements-perception.txt" "$out/"
