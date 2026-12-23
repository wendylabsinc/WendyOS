#!/bin/sh
set -eu
app=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
out=${1:?Usage: prepare.sh /absolute/output-directory}
src="$app/../../world/simlab/go2_scene"

mkdir "$out"
cp "$app/Dockerfile" "$app/server.py" "$app/wendy.json" "$out/"
cp "$src/perception_models.py" "$src/requirements-perception.txt" "$src/sam2-revision.txt" "$src/sam3-revision.txt" "$out/"

# Stage complete snapshots so the robot can start with the Hub offline.
stage_checkpoint() {
    model=$1 revision=$2
    shift 2
    if ! snapshot=$(hf download "facebook/$model" "$@" --revision "$revision" --quiet); then
        if [ "$model" = sam3 ]; then
            echo "SAM 3 checkpoint unavailable. Packaging SAM 2.1 Hiera Tiny." >&2
            return 0
        fi
        return 1
    fi
    dest="$out/checkpoints/models--facebook--$model/snapshots/$revision"
    mkdir -p "$dest" || return 1
    for file in "$@"; do
        cp -L "$snapshot/$file" "$dest/" || return 1
    done
}
stage_checkpoint sam2.1-hiera-tiny "$(cat "$src/sam2-revision.txt")" config.json processor_config.json preprocessor_config.json model.safetensors README.md
stage_checkpoint sam3 "$(cat "$src/sam3-revision.txt")" config.json processor_config.json model.safetensors LICENSE
