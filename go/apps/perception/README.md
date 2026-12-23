# Wendy perception

Run local camera detection and tracking, image comparisons, environmental sound classification, speech recognition and periodic scene descriptions. Measurements and retained model inputs go to Wendy Data. The local API reports changes, observed stable intervals, stale sources, numeric anomalies and missing expected responses. Model descriptions remain explicitly uncertain.

Build an ARM64 app from the repository root:

```sh
go/apps/perception/prepare.sh /tmp/wendy-perception
wendy json validate /tmp/wendy-perception
wendy --json run --prefix /tmp/wendy-perception --device <selector> --detach --restart-unless-stopped --yes
```

The default configuration opens no inputs. Before deploying, edit the staging directory's `config/media.json` and `config/perception.json`, using [media.example.json](media.example.json) and [perception.example.json](perception.example.json) as starting points. Remove unused sources and replace entity names. `prepare.sh` preserves these two configuration files. Files at `/data/media.json` and `/data/perception.json` override the bundled defaults; explicit `--media-config` and `--config` paths take precedence.

Pass credentials through environment variables. For example, add `"env":{"HA_TOKEN":"${HA_TOKEN}","LIVING_RTSP_URL":"${LIVING_RTSP_URL}"}` to the staged `wendy.json`. The CLI expands these from the deploying machine. The first model load downloads pinned checkpoints; subsequent runs use `/data/models`. `accelerator` accepts `auto`, `cpu` or `tensorrt`. Auto runs detection on CPU while preparing and checking the GPU engine; TensorRT requires a compatible runtime and may need several minutes for its first build.

Video sources accept `rtsp` with `url_env`, `v4l2` with a device `path`, or `replay` with a video file `path`. Audio accepts `microphone` with an optional PortAudio `device`, or `replay` with a 16 kHz PCM16 mono/stereo WAV `path`. Replay observations remain separate from physical observations. Up to eight video sources and four audio sources are configurable, with at most 16 sampled video frames per second in total. These are configuration bounds, not guaranteed throughput. Each source keeps one waiting sample and reports skipped inputs when inference falls behind.

Set `clock_error_ms` on a source or equipment mapping only when its acquisition-time error bound is known. Omission means unknown freshness, including when a camera's timestamp is only its local dequeue time. Home Assistant preserves `last_reported`, falling back to `last_updated`; repeated reads of a cached value do not extend coverage. The example cooling expectation needs known clock bounds and continuing reports from both sensors before it can distinguish a missing response from missing data.

MQTT mappings consume one timestamped JSON measurement per exact topic, using QoS 1 and a persistent client ID. For example:

```json
{"id":"reading-42","at":"2026-12-06T12:00:00Z","epoch":"sensor-boot-3","sequence":42,"value":{"number":21.5},"unit":"Cel","quality":"good"}
```

Use the actual acquisition timestamp and a sequence that increases within an epoch. `value` contains exactly one `number`, `bool` or `text`. `quality` is `good`, `degraded` or `unavailable`; optional `context` separates operating modes in learned baselines. MQTT delivery waits for the Wendy Data and local state commits before acknowledging the message. Other hardware adapters can post the full observation schema to `/v1/observations`.

The HTTP API defaults to `127.0.0.1:8098` on the device. Setting `--listen` to a non-loopback address requires `PERCEPTION_API_TOKEN` of at least 32 bytes. When set, every request requires `Authorization: Bearer <token>`.

| Endpoint | Behavior |
| --- | --- |
| `GET /healthz` | Process uptime, accepted observations and recording failures. |
| `GET /v1/state` | Current channels, freshness, stable intervals, gaps and anomalies. Filters: `source`, `entity`, `property`, `origin`, `limit`. |
| `GET /v1/events?after=<sequence>` | Recent changes and findings, up to 10,000 retained events. |
| `POST /v1/query` | Read `state`, `timeline`, `episode`, `evidence` or `alerts`; accepts the same JSON as the `perception_read` MCP tool. Physical observations are the default; tests require `origin:"replayed"` or `"simulated"`. |
| `GET /v1/memory` | Retention settings, timeline export acknowledgements and failures, unexported evictions and media archive errors. |
| `GET /v1/sources` | Home Assistant/MQTT connection and delivery status. |
| `GET /v1/media` | Media heartbeat, processed samples, time spent, pending work and drops. Reports stale after 30 seconds without a heartbeat. |
| `PUT /v1/policy` | Set a channel's tolerance, periodic check interval and anomaly threshold. |
| `PUT /v1/expectation`, `GET /v1/expectations` | Configure and inspect expected change after a trigger, such as cooling lowering temperature. |
| `POST /v1/attention/claim`, `/v1/attention/complete` | Lease pending interpretation work and acknowledge it. Claim takes `lease_ms` and optional exact `channel`; complete takes `channel` and `lease`. |
| `POST /v1/observations` | Retain and ingest a version 1 [Observation](../../internal/agent/perception/model.go). |
| `POST /v1/evidence/frames`, `/v1/evidence/audio` | Retain bounded JPEG/WAV inputs and return their content-hash record references. |

Run `wendy-perception --check-url http://127.0.0.1:8098` inside the app through Wendy's container execution tool to verify recording, unchanged intervals, a missing cooling response, freshness expiry and learning. It writes explicitly simulated test observations.

In Wendy chat, ask for a room's history with `perception_read({"mode":"timeline","entity":"living-room","from":"2026-12-06T12:00:00Z","until":"2026-12-06T18:00:00Z"})`. Follow returned cursors with the same filters and time range; use an entry's `id` for `mode:"episode"`, or add its `media_kind` and `sha256` for `mode:"evidence"`. Images and WAV clips are native MCP attachments; Wendy's native chat reads images and transcript text but does not directly process audio attachments.

Configure `notifications` in `perception.json` using the example. Conditions are `above`/`below` with a channel, threshold and exact unit, `stale` or `anomaly` with a channel, and `expectation_overdue` with an expectation ID. `dwell_ms`, `recovery_ms` and `cooldown_ms` control persistence, observed recovery and repeat suppression. Alerts remain local unless `user_ids` names explicit Wendy Cloud recipients; inspect the latest 1,024 records with `mode:"alerts"`. Retries preserve notification IDs, stop after 15 minutes, and report uncertain acknowledgements without claiming push delivery.

Learning updates numeric baselines using approved observations; it does not retrain the vision or speech models. Read `GET /v1/learning/baseline` with all channel fields plus `unit` and `context`. Submit the returned revision and up to 32 retained observation IDs:

```json
{
  "id":"unique-feedback-id", "at":"2026-12-06T12:00:00Z",
  "channel":{"source":"ha/temperature","entity":"living-room","property":"temperature","origin":"measured"},
  "unit":"Cel", "context":"", "expected_revision":0,
  "action":"normal", "observation_ids":["existing-observation-id"]
}
```

Post this to `/v1/learning`. Retries use identical contents and ID. `action:"undo"` with the current revision and no observation IDs restores the baseline before its latest explicit update. Mixed units, contexts, unknown clocks, unavailable readings, uncertain hypotheses and already learned samples are rejected. Persistent anomalies never teach themselves as normal.

Wendy Data retains keyframes for 15 minutes within a 2 GiB quota, and audio and observations for one hour within 512 MiB and 1 GiB quotas respectively. Full journals reject new records; the media workers report errors and skip input instead of claiming unrecorded evidence. The state database retains 4,096 channels, 10,000 observations and 128 attention entries. A retained evidence flag means the original write was acknowledged, not that those bytes remain available after expiry.

The local timeline groups readings into five-minute segments and retains up to 30 days, 50,000 entries or 128 MiB, plus 256 MiB of selected evidence and 64 MiB of temporary media. Set `memory.retention_days`, `max_entries`, `max_bytes`, `segment_ms`, `media_max_bytes` or `staging_max_bytes` to override these defaults. Queries report evictions, unavailable evidence and coverage gaps. Wendy Data's separate `timeline` stream retains acknowledged snapshots for up to one hour within 256 MiB; export it like the other streams.

For longer retention, export each stream to another machine before it expires. Continuous export can reclaim acknowledged device storage:

```sh
mkdir -p ./perception-archive
wendy data export-stream dev.wendy.perception observations --device <selector> \
  --follow --reclaim --interval 1s -o ./perception-archive/observations
```

Repeat for `frames` and `audio` with separate output prefixes. Exports are checksummed `.wdr` records; join media using each observation's `evidence` references. This app records sampled inputs, not full-rate camera footage, and does not automatically upload them, commission Wendy World, or control appliances.
