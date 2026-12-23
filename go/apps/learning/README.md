# Ad-hoc learning demo

Run all six CPU recipes through recording, dataset transfer, training, local evaluation,
activation, prediction, and invalidation after a sensor binding changes:

```sh
sh go/apps/learning/demo.sh /tmp/learning-demo
```

Requires Go, Python 3.12 and package-download access. The output directory must be new.
Open `report.html` there; `report.json` and each task's dataset, candidate, evaluation,
prediction and perception observations contain the evidence. Local mode starts two
loopback HTTP services and writes fsynced `.wdr` files. It does not exercise the Agent
or Wendy Net. Generated images and audio stay in the output directory.

The examples are procedural scans, drawer images, pump audio, motor measurements,
tool motions and tactile windows. All carry `domain: simulation`. Reported accuracy
applies only to these fixtures. Prediction timing excludes feature extraction,
acquisition, transport and durable recording. No robot commands are issued.

## Wendy devices

Stage once, then deploy to each selected device with a distinct `LEARNING_DEVICE`
and owner token. Set `LEARNING_TOKEN` and `LEARNING_PEER_TOKEN` to random strings
of at least 32 characters; use the same peer token for this demo's two devices.
The peer token allows training and candidate retrieval, but cannot activate models
or retrieve frozen datasets. Treat it as access to a shared demo trainer.

```sh
sh go/apps/learning/prepare.sh /tmp/learning-app
wendy json validate /tmp/learning-app
wendy --json run --prefix /tmp/learning-app --device <device-selector> --detach --yes
```

The app declares isolated Wendy Net networking, TCP service port 18099 mapped to
container port 8099, persistent storage, and five durable Wendy Data streams.
After checking app state and `/healthz`, use Wendy MCP `container_exec` on the
consumer app `dev.wendy.learning` to execute:

```sh
python -m wendy_learning.demo --owner-url http://127.0.0.1:8099 \
  --trainer-device <trainer-LEARNING_DEVICE> --output /data/learning-demo
```

The trainer is selected through DNS-SD; requests use its resolved address and port
and the configured peer token. `--trainer-url` accepts an explicit service origin
instead. Without a trainer option, the consumer trains locally. `--family` selects
one recipe. The output directory must be new on each run.

`--room-file /path/room.json` reads `site.id` and `site.modelRevision` from an exported
digital twin Room; the fixture data remains simulated. Per-task `observations.json`
uses the perception Observation schema with simulated origin and prediction evidence.
The demo does not publish these observations or update a live twin automatically.

Export Agent-retained evidence through Wendy Data, for example:

```sh
wendy data export-stream dev.wendy.learning predictions --device <device-selector> -o /tmp/predictions.wdr
```

Use the same command for `inputs`, `labels`, `media` and `lifecycle`. Agent journals
have one-day retention and bounded storage. The learning store retains frozen
datasets and models under a separate 256 MiB quota; this demo has no automatic pruning.
From a prepared environment, `python -m wendy_learning.verify --report report.json
--exports /path/to/exports --device <LEARNING_DEVICE>` checks all five exports against
the report, including prediction-to-input joins, payload hashes and uncertainty.

## Bring recorded examples

From a prepared Python environment with `LEARNING_TOKEN` set, ask for a model:

```sh
python -m wendy_learning learn "Recognize a running pump" --device <device-selector>
```

This opens a Wendy Net forward and watches local Wendy Data exports from
`dev.wendy.perception`. The service extracts image, audio and numeric features,
selects one of the six recipes using intent keywords and source metadata, groups
verified examples, trains, evaluates, activates and follows new inputs. It reports
missing sources or labels. This is a bounded recipe selector, not a general language
model. Imported recordings remain recorded inference unless their acquisition
timestamps establish freshness. Exports never reclaim device records.

Use `--app dev.wendy.learning` for existing learning records, with `--source-device`
matching their recorded device identity. `--domain simulation` explicitly permits
fixtures. `--url` selects an existing endpoint; `--no-import` uses records already
arriving there. Requests survive restarts, preserve held-out groups and allow three
fits by default. Camera/audio hypotheses never supply their own labels. To label a
reported input, save its reference as JSON and run `python -m wendy_learning label
<request-id> --device <device-selector> --input-file input.json --target running`.

The owner API exposes `/v1/sources` and `/v1/learn`; posting `{"enabled":false}` to
`/v1/learn/<id>/control` pauses a request. Sensor applications can register a task
contract at `/v1/sources` and submit retained inputs and verified labels at
`/v1/records`. Set the service's optional `LEARNING_TRAINER_DEVICE` to use a configured
Wendy Net peer, with local training when that peer is absent. The lower-level bind,
dataset, job, activation and prediction APIs remain available for explicit control.

For tests, install `requirements.lock` into a virtual environment and run from a
prepared staging directory:

```sh
OPENBLAS_NUM_THREADS=1 python -W error -m unittest discover -s tests -q
```
