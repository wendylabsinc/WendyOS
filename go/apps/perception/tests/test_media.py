import json
from pathlib import Path
import tempfile
import unittest

import numpy as np

from media.capture import load_config
from media.core import Changes, Latest, Sample, SpeechBuffer, Tracks, audio_features, keyframe, observation, wav_bytes


def sample(sequence, at=1., image=None, epoch="one", source="camera"):
    return Sample(source, "room", "replayed", epoch, sequence, at,
                  image if image is not None else np.zeros((90, 160, 3), np.uint8), 0)


class TemporalTests(unittest.TestCase):
    def test_stationary_object_remains_different_without_motion(self):
        changes = Changes()
        self.assertEqual(changes.update(sample(1))["comparison"], "unknown")
        image = np.zeros((90, 160, 3), np.uint8)
        image[20:40, 30:70] = 200
        first = changes.update(sample(2, 2, image))
        later = changes.update(sample(3, 3, image))
        self.assertGreater(first["motion"], .04)
        self.assertEqual(later["motion"], 0)
        self.assertEqual(first["reference_change"], later["reference_change"])
        self.assertGreater(later["reference_change"], .04)

    def test_gap_restart_and_global_brightness_are_not_local_changes(self):
        changes = Changes()
        changes.update(sample(1))
        bright = np.full((90, 160, 3), 100, np.uint8)
        self.assertEqual(changes.update(sample(2, 2, bright))["motion"], 0)
        self.assertEqual(changes.update(sample(3, 10, bright))["comparison"], "unknown")
        self.assertEqual(changes.update(sample(4, 11, bright, "two"))["comparison"], "unknown")

    def test_queue_bounds_fairness_and_drop_accounting(self):
        queue = Latest(2)
        queue.put(sample(1, source="one"))
        queue.put(sample(1, source="two"))
        queue.put(sample(2, source="one"))
        current = queue.get()
        self.assertEqual((current.source, current.sequence, current.dropped), ("one", 2, 1))
        self.assertEqual(queue.get().source, "two")
        self.assertEqual(queue.dropped, 1)
        queue.close()
        queue.put(sample(3))
        self.assertIsNone(queue.get())

    def test_tracks_expire_across_gaps_and_epochs(self):
        tracks = Tracks()
        detection = {"label": "cat", "score": .9, "box": [10, 10, 40, 40]}
        a = tracks.update([detection], sample(1))[0]
        b = tracks.update([dict(detection, box=[12, 10, 42, 40])], sample(2, 2))[0]
        self.assertEqual(a["track"], b["track"])
        c = tracks.update([detection], sample(3, 10))[0]
        self.assertNotEqual(b["track"], c["track"])
        d = tracks.update([detection], sample(4, 11, epoch="new"))[0]
        self.assertNotEqual(c["track"], d["track"])

    def test_audio_silence_clipping_and_nonfinite(self):
        self.assertEqual(audio_features(np.zeros(32000))["level_dbfs"], -120)
        self.assertEqual(audio_features(np.ones(32000))["quality"], "degraded")
        with self.assertRaises(ValueError):
            audio_features([float("nan")])
        self.assertLess(len(wav_bytes(np.zeros(64000))), 160 << 10)

    def test_speech_keeps_context_but_never_bridges_missing_audio(self):
        buffer = SpeechBuffer()
        ref = {"source_id": "audio", "record_id": "one", "retained": True}
        def chunk(sequence, at):
            return sample(sequence, at, np.zeros(32000, np.float32))
        self.assertEqual(buffer.update(chunk(1, 0), ref, False), [])
        self.assertEqual(buffer.update(chunk(2, 2), ref, True), [])
        completed = buffer.update(chunk(3, 4), ref, False)
        self.assertEqual(len(completed), 1)
        self.assertAlmostEqual(completed[0].at, 1.7)
        self.assertEqual(len(completed[0].payload[0]), 68800)
        self.assertFalse(completed[0].payload[2])
        buffer.update(chunk(4, 6), ref, True)
        interrupted = buffer.update(chunk(6, 10), ref, True)
        self.assertTrue(interrupted[0].payload[2])
        final = buffer.expire(16)
        self.assertTrue(final.payload[2])
        self.assertEqual(final.at, 10)

    def test_long_speech_is_bounded_and_marked_partial(self):
        buffer = SpeechBuffer()
        results = []
        for i in range(10):
            results.extend(buffer.update(sample(i+1, 2*i, np.zeros(32000, np.float32)), {}, True))
        self.assertEqual(len(results), 2)
        self.assertTrue(all(item.payload[2] for item in results))
        self.assertTrue(all(len(item.payload[0]) <= 160000 for item in results))

    def test_evidence_and_unknown_clock_are_explicit(self):
        item = sample(1)
        item.origin = "measured"
        item.clock_error_ms = None
        payload, decoded = keyframe(item.payload)
        self.assertTrue(payload.startswith(b"\xff\xd8"))
        self.assertLessEqual(len(payload), 160 << 10)
        record = observation(item, "motion", 0., "pixels", "1", [{"source_id": "camera", "record_id": "digest", "retained": False}])
        self.assertEqual(record["origin"], "inferred")
        self.assertNotIn("clock_error_ms", record)
        self.assertFalse(record["evidence"][0]["retained"])

    def test_config_rejects_duplicate_and_unbounded_sources(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)/"media.json"
            source = {"id": "cam", "entity": "room", "kind": "rtsp", "url_env": "CAMERA_URL"}
            for value in ({"version": 1, "video": [source, source]},
                          {"version": 1, "video": [dict(source, fps=1000)]},
                          {"version": 1, "video": [dict(source, clock_error_ms=float("nan"))]},
                          {"version": 1, "unexpected": True}):
                path.write_text(json.dumps(value))
                with self.assertRaises(ValueError):
                    load_config(path)


if __name__ == "__main__":
    unittest.main()
