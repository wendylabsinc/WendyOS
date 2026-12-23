# Continuously upload Wendy Data

This campaign records available cameras, audio inputs, ROS 2 graphs, device telemetry,
and application records. While armed, it records successive one-minute episodes and
uploads each sealed episode to the device’s Wendy Data tenant. Sources can have gaps
while one episode seals and the next starts.

Use a Cloud-enrolled WendyOS device with a provisioned Wendy Data tenant. The
`wendy` destination uses the tenant UUID in the device certificate. If the
agent or Data operator predates UUID routing, set `upload.destination` in
[campaign.yaml](campaign.yaml) to `<data-tenant-slug>.ingest.data.wendy.dev`,
using your tenant's Data slug.

Sign in to the device's Cloud organization with `wendy auth login`. From this
directory, deploy the campaign and check the active recording.

```sh
device=my-device
wendy data campaign deploy campaign.yaml --device "$device"
wendy data status --device "$device"
```

After the first minute, inspect a finalized episode to check its sources and upload state.

```sh
wendy data episodes --device "$device"
wendy data inspect <episode-id> --device "$device"
```

Once indexed, find the episode in the hosted catalogue and download its telemetry with
a [tenant service certificate](../../go/internal/cli/assets/docs/clients/wendy-cli/commands/data.md#hosted-episodes).

```sh
wendy data cloud episodes --campaign cloud-upload-demo
wendy data cloud download <episode-id> telemetry.jsonl -o telemetry.jsonl
```

Disarm the campaign to stop recording. Its plan stays on the device for the next run.

```sh
wendy data campaign disarm cloud-upload-demo --device "$device"
```
