#!/bin/bash
set -eo pipefail
source /opt/ros/humble/setup.bash
source /opt/wendy-g1/ros_ws/install/setup.bash
export G1_COMMAND_SOCKET="$(mktemp -d)/ingress.sock"
ros2 run g1_command_ingress g1_command_ingress &
ingress=$!
ros2 run foxglove_bridge foxglove_bridge --ros-args -p port:=8765 -p 'capabilities:=[connectionGraph]' &
fox=$!
python3 workbench.py &
world=$!
trap 'kill "$world" "$ingress" "$fox" 2>/dev/null || true' EXIT
wait -n "$world" "$ingress" "$fox"
