"""Small, versioned sensor transforms shared by fitting and runtime inference."""

import io
import wave

import numpy as np

from .contracts import digest, identifier


LIDAR_BEAMS = np.arange(0, 1800, 5)


def lidar_residuals(observed, expected):
    """The existing G1 scorer's 36 residual features, with identical ordering."""
    observed = np.asarray(observed)
    expected = np.atleast_2d(expected)
    if (observed.shape != (360,) or expected.ndim != 2 or expected.shape[1] != 360
            or not 1 <= len(expected) <= 64 or not np.isfinite(observed).all()
            or not np.isfinite(expected).all() or np.any(observed < 0) or np.any(expected < 0)):
        raise ValueError("LiDAR residuals require 360 nonnegative ranges and at most 64 candidates")
    valid = observed > 0
    if valid.sum() < 12:
        raise ValueError("insufficient LiDAR returns for scoring")
    residual = expected[:, valid] - observed[valid]
    absolute = np.abs(residual)
    result, names = [], []
    def add(name, value):
        names.append(name)
        result.append(value)
    add("valid_fraction", np.full(len(expected), valid.mean()))
    add("expected_missing_fraction", (expected[:, valid] == 0).mean(axis=1))
    for q in (.1, .25, .5, .75, .9, .95):
        add(f"absolute_q{q}", np.quantile(absolute, q, axis=1))
    for cap in (.1, .25, .5, 1., 2.):
        add(f"clipped_mean_{cap}", np.minimum(absolute, cap).mean(axis=1))
    for threshold in (.05, .1, .2, .4, .8):
        add(f"inlier_{threshold}", (absolute < threshold).mean(axis=1))
    add("positive_residual_fraction", (residual > .2).mean(axis=1))
    add("negative_residual_fraction", (residual < -.2).mean(axis=1))
    for ring in range(5):
        mask = valid & ((LIDAR_BEAMS // 360) == ring)
        diff = np.abs(expected[:, mask] - observed[mask])
        add(f"ring_{ring}_valid", np.full(len(expected), mask.sum() / 72))
        add(f"ring_{ring}_clipped", np.minimum(diff, 1.).mean(axis=1) if mask.any() else np.ones(len(expected)))
        add(f"ring_{ring}_inliers", (diff < .2).mean(axis=1) if mask.any() else np.zeros(len(expected)))
    add("observed_mean_range", np.full(len(expected), observed[valid].mean()))
    return np.array(result, dtype=np.float32).T, names


def image_descriptor(payload, crop=None):
    """A fixed-view crop descriptor. The task scope must bind the camera and crop."""
    from PIL import Image
    if not isinstance(payload, bytes) or not 1 <= len(payload) <= 1024 * 1024:
        raise ValueError("image input exceeds byte budget")
    with Image.open(io.BytesIO(payload)) as source:
        if source.width * source.height > 4_000_000 or min(source.size) < 8:
            raise ValueError("image dimensions exceed the bounded extractor")
        source.load()
        image = source.convert("RGB")
    if crop is not None:
        box = np.asarray(crop, dtype=float)
        if box.shape != (4,) or not np.isfinite(box).all() or np.any(box < 0) or np.any(box > 1) or np.any(box[2:] <= box[:2]):
            raise ValueError("crop must be normalized left/top/right/bottom")
        bounds = (box * [image.width, image.height, image.width, image.height]).astype(int)
        if np.any(bounds[2:] - bounds[:2] < 8):
            raise ValueError("image crop must be at least 8x8")
        image = image.crop(tuple(bounds))
    small = np.asarray(image.resize((8, 8), Image.Resampling.BOX), dtype=np.float32) / 255.
    gray = small @ np.array([.299, .587, .114], dtype=np.float32)
    gy, gx = np.gradient(gray)
    values = np.concatenate((small.reshape(-1), gx.reshape(-1), gy.reshape(-1)))
    names = [f"rgb_{y}_{x}_{c}" for y in range(8) for x in range(8) for c in ("r", "g", "b")]
    names += [f"gradient_{axis}_{y}_{x}" for axis in ("x", "y") for y in range(8) for x in range(8)]
    return values, names, "wendy.image-grid.v1/" + digest({"crop": crop})


def acoustic_descriptor(payload):
    """Spectral level, variability, and change over one 16 kHz PCM16 window."""
    if not isinstance(payload, bytes) or not 1 <= len(payload) <= 128 * 1024:
        raise ValueError("audio input exceeds byte budget")
    with wave.open(io.BytesIO(payload)) as wav:
        if wav.getframerate() != 16000 or wav.getsampwidth() != 2 or wav.getnchannels() != 1 or wav.getcomptype() != "NONE":
            raise ValueError("audio features require mono 16 kHz PCM16 WAV")
        if not 1600 <= wav.getnframes() <= 32000:
            raise ValueError("audio feature window must be 0.1..2 seconds")
        pcm_bytes = wav.readframes(wav.getnframes())
        if len(pcm_bytes) != wav.getnframes() * 2:
            raise ValueError("truncated WAV")
    pcm = np.frombuffer(pcm_bytes, dtype="<i2").astype(float) / 32768.
    if np.mean(np.abs(pcm) >= .999) > .01:
        raise ValueError("clipped audio cannot produce a reliable state observation")
    windows = np.lib.stride_tricks.sliding_window_view(pcm, 400)[::160]
    power = np.abs(np.fft.rfft(windows * np.hanning(400), n=512))**2 / 400.
    frequency = np.fft.rfftfreq(512, 1. / 16000.)
    edges = np.geomspace(60., 8000., 17)
    bands = np.stack([np.log10(np.maximum(power[:, (frequency >= a) & (frequency < b)].mean(axis=1), 1e-10))
                      for a, b in zip(edges, edges[1:])], axis=1)
    values = np.concatenate((bands.mean(axis=0), bands.std(axis=0), bands[-1] - bands[0],
                             [np.sqrt(np.mean(pcm**2)), np.max(np.abs(pcm)), np.mean(np.diff(np.signbit(pcm)))]))
    names = [f"band_{i}_{stat}" for stat in ("mean", "std", "change") for i in range(16)]
    names += ["rms", "peak", "zero_crossing_rate"]
    return values, names, "wendy.audio-spectrum.v1"


def tactile_descriptor(samples, timestamps_ns, channels, units):
    """Summarize a contiguous measured window; gaps never become implicit samples."""
    data = np.asarray(samples, dtype=float)
    stamps = np.asarray(timestamps_ns)
    if (data.ndim != 2 or not 4 <= len(data) <= 4096 or not 1 <= data.shape[1] <= 64
            or len(channels) != data.shape[1] or len(units) != data.shape[1]
            or len(set(channels)) != len(channels) or not np.isfinite(data).all()):
        raise ValueError("invalid tactile window or channel schema")
    for name in channels:
        identifier(name, "channel")
    if any(not isinstance(unit, str) or not unit or len(unit) > 32 for unit in units):
        raise ValueError("tactile channels require declared units")
    if stamps.shape != (len(data),) or stamps.dtype.kind not in "iu" or np.any(stamps < 0):
        raise ValueError("tactile window requires acquisition nanoseconds")
    deltas = np.diff(stamps.astype(np.int64))
    if np.any(deltas <= 0) or deltas.max() > np.median(deltas) * 1.5 or stamps[-1] - stamps[0] > 2_000_000_000:
        raise ValueError("tactile window contains a gap, reversed time, or exceeds two seconds")
    elapsed = (stamps[-1] - stamps[0]) / 1e9
    values = np.concatenate((data.mean(axis=0), data.std(axis=0), data[-1], data.max(axis=0),
                             (data[-1] - data[0]) / elapsed,
                             np.sqrt(np.mean((np.diff(data, axis=0) / (deltas[:, None] / 1e9))**2, axis=0))))
    names = [f"{name}.{stat}" for stat in ("mean", "std", "last", "max", "slope", "derivative_rms") for name in channels]
    return values, names, "wendy.tactile-window.v1/" + digest({"channels": channels, "units": units})


def dynamics_descriptor(state, action, state_names, action_names):
    values = np.asarray([*state, *action], dtype=float)
    names = ["state." + name for name in state_names] + ["action." + name for name in action_names]
    if (not state or not action or len(state) != len(state_names) or len(action) != len(action_names)
            or len(values) > 512 or values.ndim != 1 or not np.isfinite(values).all() or len(set(names)) != len(names)):
        raise ValueError("dynamics features require current state and commanded action with distinct names")
    for name in names:
        identifier(name, "feature")
    return values, names, "wendy.local-dynamics.v1/" + digest(names)
