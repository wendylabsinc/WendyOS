#!/bin/sh
set -eu
app=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
output=${1:?usage: demo.sh /absolute/new-output-directory}
case "$output" in /*) ;; *) echo 'output directory must be absolute' >&2; exit 1 ;; esac
stage=$(mktemp -d "${TMPDIR:-/tmp}/wendy-learning.XXXXXX")
sh "$app/prepare.sh" "$stage"
"${PYTHON:-python3.12}" -m venv "$stage/venv"
"$stage/venv/bin/python" -m pip install --quiet --require-hashes -r "$stage/requirements.lock"
cd "$stage"
export OPENBLAS_NUM_THREADS=1 OMP_NUM_THREADS=1 PYTHONDONTWRITEBYTECODE=1
exec "$stage/venv/bin/python" -m wendy_learning.demo --output "$output"
