# Exxon thermal-only profile

Requires a Wendy Agent with [TOPDON Max PR #3258](https://github.com/wendylabsinc/WendyOS/pull/3258).
ThermalNotify reads its ROS 2 temperature topic through `sensor-read`; no RGB
model, camera-node access, admin entitlement or Console edge detector is used.

Prepare a new, self-contained build context locally:

```sh
python3 prepare.py /tmp/exxon-thermalnotify
docker build -t thermalnotify-exxon:local /tmp/exxon-thermalnotify
```

The profile sets **50°C**, with **two seconds** of distinct fresh readings above
that limit before an alert and two seconds at or below it to rearm. Stale,
repeated or invalid readings cannot trigger or rearm. Configure
`THERMAL_NOTIFY_THRESHOLD_CELSIUS` and `THERMAL_NOTIFY_HOLD_SECONDS` in `wendy.json`.

Before any deployment, verify `THERMAL_SENSOR_TOPIC` against the device's
`wendy data sources` output and use that exact topic in `campaign.yaml` too.
`THERMAL_RECORDING_CAMPAIGN` must match the deployed, armed campaign name.
The profile starts in `monitor-only`: local detection and recording events
remain active, but Cloud sends are off. To enable phone alerts, select `cloud`,
set `THERMAL_NOTIFY_USER_IDS` to intended organization member UUIDs (empty means
all organization roles), and enable the app's Cloud notification grant.

The campaign stores temperature data plus a heatmap, with a requested five
seconds of temperature history and ten seconds after the trigger. Buffer limits
may shorten that history; the heatmap begins at the trigger. Upload is manual.
No campaign notification block is included: ThermalNotify owns critical alerts.

An event carries the same UUID as its notification, the measured maximum,
threshold, hottest pixel and source acquisition timestamp. Recording is queued
at detection independently of Cloud retries, including in monitor-only mode.
A socket acknowledgement means buffered/recorded, not a finalized episode.
An uncertain acknowledgement is logged and not retried because the legacy
socket does not deduplicate events. Pending events/alerts are in memory and do
not survive app restarts. Confirm episode creation and phone receipt separately.

Local checks (from the ThermalNotify project directory):

```sh
swift test --force-resolved-versions
python3 -m unittest discover -s Tests/Python -v
docker run --rm -v "$PWD/Tests/Python:/checks:ro" thermalnotify-exxon:local \
  python3 /checks/ros_recording_integration.py
```

The container check publishes synthetic temperatures over real ROS 2 and uses
a fake Wendy Data socket. It sends no Cloud notifications and deploys nothing.
