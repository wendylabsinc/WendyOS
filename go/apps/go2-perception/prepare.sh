#!/bin/sh
set -eu
app=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
out=${1:?Usage: prepare.sh /absolute/output-directory}
src="$app/../../world/simlab/go2_scene"
revision=$(cat "$src/sam3-revision.txt")
checkpoint_file() {
    hf download facebook/sam3 "$1" --revision "$revision" --quiet
}
config=$(checkpoint_file config.json)
processor=$(checkpoint_file processor_config.json)
weights=$(checkpoint_file model.safetensors)
license=$(checkpoint_file LICENSE)
mkdir "$out"
cp "$app/Dockerfile" "$app/server.py" "$app/wendy.json" "$out/"
cp "$src/perception_models.py" "$src/requirements-perception.txt" "$src/sam3-revision.txt" "$out/"
dest="$out/sam3/snapshots/$revision"
mkdir -p "$dest"
cp -L "$config" "$processor" "$weights" "$license" "$dest/"
