#!/bin/bash
set -eo pipefail
source /opt/ros/humble/setup.bash
source /opt/wendy-go2/ros_ws/install/setup.bash
export GO2_COMMAND_SOCKET="$(mktemp -d)/ingress.sock"
ros2 run go2_command_ingress go2_command_ingress &
ingress=$!
ros2 run foxglove_bridge foxglove_bridge --ros-args -p port:="${TWIN_FOXGLOVE_PORT:-8766}" -p 'capabilities:=[connectionGraph]' &
fox=$!
python3 workbench.py &
world=$!
trap 'kill "$world" "$ingress" "$fox" 2>/dev/null || true' EXIT
wait -n "$world" "$ingress" "$fox"
