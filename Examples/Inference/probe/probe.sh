#!/bin/sh
set -eu
mkdir -p /www
instance=$(cat /proc/sys/kernel/random/uuid)
started_ticks=$(awk '{print $22}' /proc/1/stat)
ready_uptime=$(cut -d ' ' -f 1 /proc/uptime)
printf '{"app":"sh.wendy.inference.probe","instance":"%s","pid1_start_ticks":%s,"ready_uptime_s":%s}\n' "$instance" "$started_ticks" "$ready_uptime" > /www/health
exec httpd -f -p 127.0.0.1:18091 -h /www
