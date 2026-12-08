# Fixed room-camera perception

The room-perception app uses its own Stagefile, camera bindings, measured site poses and YOLO model. Stage the YOLO file at `models/yolo11n.onnx` using the export recorded in `models/provenance.json`.

`GET /v1/rooms/{id}/camera-pins` on the digital twin returns projected sightings from this service on the same gateway. Each sighting carries its source image hash, camera receipt time, calibration ID, uncertainty in metres and expiry. The twin checks the model digest against the saved scan. Positions use scan X and negative Z in metres.

The `g1-office` directory contains the separate offline G1 model and table-edge estimator. Office inference requires the site's `office_multimodal_bank.npz` and `multimodal_office_localizer.pt`.
