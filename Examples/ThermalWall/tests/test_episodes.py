import json
import os
import shutil
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import episodes
import mcapfile
import support_mcap as build

FIXTURES = os.path.join(os.path.dirname(os.path.abspath(__file__)), "fixtures")
FROM_TRIGGER = os.path.join(FIXTURES, "episode-from-trigger")
WITH_PREROLL = os.path.join(FIXTURES, "episode-with-preroll")
KEY = "ros2_sensorlink_domain-0"
MID = "/sensorlink/wall_mid/thermal"
SECOND = 10**9


class Clock(unittest.TestCase):
    # Wall time 1000 s is episode time 0 (the trigger); a second later the
    # wall clock has gained one millisecond on the episode's clock.
    PAIRS = [(1000 * SECOND, 0), (1001 * SECOND + 1_000_000, 1 * SECOND)]

    def test_at_and_between_samples(self):
        clock = episodes.ClockMapping(self.PAIRS)
        self.assertEqual(clock.to_episode_nanos(1000 * SECOND), 0)
        self.assertEqual(clock.to_episode_nanos(1001 * SECOND + 1_000_000), SECOND)
        # Halfway between the samples, half the drift has been taken up.
        self.assertEqual(clock.to_episode_nanos(1000 * SECOND + 500_500_000), 500_000_000)

    def test_a_reading_taken_before_the_trigger_is_negative(self):
        clock = episodes.ClockMapping(self.PAIRS)
        self.assertEqual(clock.to_episode_nanos(997 * SECOND + 600_000_000), -2_400_000_000)
        self.assertAlmostEqual(clock.to_seconds(997 * SECOND + 600_000_000), -2.4)

    def test_after_the_last_sample_its_offset_holds(self):
        clock = episodes.ClockMapping(self.PAIRS)
        self.assertEqual(clock.to_episode_nanos(1011 * SECOND + 1_000_000), 11 * SECOND)

    def test_one_sample_is_a_fixed_offset(self):
        clock = episodes.ClockMapping([(1000 * SECOND, 250_000_000)])
        self.assertEqual(clock.to_episode_nanos(999 * SECOND), -750_000_000)
        self.assertEqual(clock.to_episode_nanos(1003 * SECOND), 3_250_000_000)

    def test_samples_in_any_order(self):
        clock = episodes.ClockMapping(list(reversed(self.PAIRS)))
        self.assertEqual(clock.to_episode_nanos(1000 * SECOND), 0)

    def test_no_samples(self):
        with self.assertRaises(ValueError):
            episodes.ClockMapping([])

    def test_reading_the_agents_clock_samples(self):
        pairs = episodes.read_clock_samples(os.path.join(WITH_PREROLL, "ros2", KEY + "-clock_samples.jsonl"))
        self.assertEqual(len(pairs), 3)
        wall, episode = pairs[0]
        self.assertGreater(wall, 1_700_000_000 * SECOND)
        self.assertTrue(0 < episode < SECOND)


class EpisodeFromTrigger(unittest.TestCase):
    """What today's agent records: the bag starts at the trigger."""

    @classmethod
    def setUpClass(cls):
        cls.episode = episodes.load_episode(FROM_TRIGGER)

    def test_manifest_facts(self):
        episode = self.episode
        self.assertEqual(episode.id, "episode-from-trigger")
        self.assertRegex(episode.manifest_id, r"^\d{8}T\d{6}Z-[0-9a-f]+$")
        self.assertEqual((episode.campaign, episode.trigger_reason, episode.trigger_expression), ("thermal-wall-alerts", "event:thermal_alert", "event=thermal_alert"))
        self.assertGreater(episode.trigger_time, 1_700_000_000)
        self.assertIsNone(episode.problem)

    def test_three_sensors_forty_readings_each_all_after_the_trigger(self):
        self.assertEqual(sorted(self.episode.tracks), ["/sensorlink/wall_left/thermal", MID, "/sensorlink/wall_right/thermal"])
        for track in self.episode.tracks.values():
            self.assertEqual(len(track.times), 40)
            self.assertEqual(track.times, sorted(track.times))
            self.assertGreater(track.times[0], 0.0)
            self.assertLess(track.times[-1], 5.1)
        self.assertTrue(self.episode.starts_at_trigger())
        before, after = self.episode.span()
        self.assertEqual(before, 0.0)
        self.assertAlmostEqual(after, 4.99, delta=0.1)

    def test_readings_are_placed_when_taken_not_when_they_arrived(self):
        recording = mcapfile.read(os.path.join(FROM_TRIGGER, "ros2", KEY, KEY + "_0.mcap"))
        clock = episodes.ClockMapping(episodes.read_clock_samples(os.path.join(FROM_TRIGGER, "ros2", KEY + "-clock_samples.jsonl")))
        left = [m for m in recording.messages if m.channel.topic == "/sensorlink/wall_left/thermal"]
        track = self.episode.tracks["/sensorlink/wall_left/thermal"]
        for message, seconds in zip(left, track.times):
            self.assertAlmostEqual(seconds, clock.to_seconds(message.publish_time), places=9)
            # This board's readings were taken 40 ms before they arrived.
            self.assertAlmostEqual(clock.to_seconds(message.log_time) - seconds, 0.040, delta=0.002)

    def test_the_hot_sensor_warms_up_over_the_episode(self):
        track = self.episode.tracks[MID]
        encoding, width, height, first = track.reading(0)
        self.assertEqual((encoding, width, height, len(first)), ("16SC1", 32, 24, 768))
        last = track.reading(39)[3]
        self.assertGreater(max(last), max(first) + 25)

    def test_the_trigger_event_names_the_sensor(self):
        event = self.episode.trigger_event()
        self.assertEqual(event["name"], "thermal_alert")
        self.assertAlmostEqual(event["t"], 0.0, delta=0.1)
        self.assertEqual(event["attributes"]["rule_id"], "f1x7ure0")
        self.assertEqual(self.episode.trigger_sensor(), MID)


class EpisodeWithPreRoll(unittest.TestCase):
    """The same recorder started before the trigger."""

    @classmethod
    def setUpClass(cls):
        cls.episode = episodes.load_episode(WITH_PREROLL)

    def test_readings_from_before_the_trigger(self):
        self.assertFalse(self.episode.starts_at_trigger())
        before, after = self.episode.span()
        self.assertAlmostEqual(before, 3.05, delta=0.1)
        self.assertAlmostEqual(after, 1.87, delta=0.1)
        for track in self.episode.tracks.values():
            self.assertEqual(len(track.times), 40)
            # 24 readings were sent ahead of the event; the one sent with it
            # may have been taken just before it.
            self.assertIn(len([t for t in track.times if t < 0]), (24, 25))
            self.assertEqual(track.times, sorted(track.times))
            steps = [b - a for a, b in zip(track.times, track.times[1:])]
            self.assertAlmostEqual(min(steps), 0.125, delta=0.03)
            self.assertAlmostEqual(max(steps), 0.125, delta=0.03)

    def test_the_story_is_in_the_right_order(self):
        """A hand comes in, then the flame, then the trigger."""
        track = self.episode.tracks[MID]
        maxima = [(t, max(track.reading(i)[3])) for i, t in enumerate(track.times)]
        self.assertLess(maxima[0][1], 28)  # three seconds before: nothing there yet
        hand = [v for t, v in maxima if -1.0 < t < -0.6]
        self.assertTrue(all(30 < v < 45 for v in hand), hand)  # the hand, not yet the flame
        self.assertGreater(max(v for t, v in maxima if -0.2 < t < 0.5), 120)  # the flame
        self.assertEqual(self.episode.trigger_sensor(), MID)

    def test_all_sensors_share_one_timeline(self):
        firsts = [track.times[0] for track in self.episode.tracks.values()]
        self.assertLess(max(firsts) - min(firsts), 0.06)


class Timing(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.timing = episodes.load_episode(WITH_PREROLL).timing

    def test_clock_echo_with_its_uncertainty(self):
        facts = episodes.timing_facts(self.timing["/sensorlink/wall_left/thermal"])
        self.assertEqual(facts["method"], "echo")
        self.assertRegex(facts["text"], r"^Timing: placed by clock echo, within ±\d\.\d ms\.$")
        self.assertTrue(0.0003 < facts["uncertainty_seconds"] < 0.005)
        self.assertEqual(facts["readings"], 40)

    def test_arrival_estimate(self):
        facts = episodes.timing_facts(self.timing[MID])
        self.assertEqual(facts["method"], "arrival_estimate")
        self.assertIn("placed by arrival estimate", facts["text"])
        self.assertIsNone(facts["uncertainty_seconds"])

    def test_stamped_on_arrival(self):
        facts = episodes.timing_facts(self.timing["/sensorlink/wall_right/thermal"])
        self.assertEqual(facts["method"], "arrival")
        self.assertIn("stamped on arrival", facts["text"])

    def test_absent_timing_says_nothing(self):
        self.assertIsNone(episodes.timing_facts(None))
        self.assertIsNone(episodes.timing_facts([]))

    def test_mixed_methods_are_counted(self):
        echo = {"mapping_method": "two_way_echo", "timestamp_uncertainty_nanos": "900000"}
        facts = episodes.timing_facts([echo, echo, {"mapping_method": "one_way_arrival", "timestamp_uncertainty_nanos": "unbounded"}])
        self.assertEqual(facts["method"], "mixed")
        self.assertIn("2 of 3 readings placed by clock echo", facts["text"])
        self.assertIn("1 of 3 readings placed by arrival estimate", facts["text"])

    def test_echo_without_a_board_uncertainty(self):
        facts = episodes.timing_facts([{"mapping_method": "two_way_echo", "timestamp_uncertainty_nanos": "unbounded", "mapping_uncertainty_nanos": "700000"}])
        self.assertIn("mapping within ±0.7 ms", facts["text"])
        self.assertIsNone(facts["uncertainty_seconds"])


class Trouble(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = self.tmp.name

    def copy(self, name="episode"):
        target = os.path.join(self.root, name)
        shutil.copytree(FROM_TRIGGER, target)
        return target

    def test_a_compressed_recording_is_named_not_guessed(self):
        directory = self.copy()
        records = build.schema(1, "sensor_msgs/msg/Image") + build.channel(1, 1, MID) + build.message(1, 0, 5, 5, b"")
        with open(os.path.join(directory, "ros2", KEY, KEY + "_0.mcap"), "wb") as handle:
            handle.write(build.file(build.header(), build.chunk(records, compression="zstd", stored=b"\x28\xb5\x2f\xfd")))
        episode = episodes.load_episode(directory)
        self.assertEqual(episode.tracks, {})
        self.assertIn("unsupported compression zstd", episode.problem)

    def test_an_episode_without_a_recording(self):
        directory = self.copy()
        shutil.rmtree(os.path.join(directory, "ros2"))
        episode = episodes.load_episode(directory)
        self.assertEqual(episode.problem, "The episode holds no ROS 2 recording.")
        self.assertEqual(episode.campaign, "thermal-wall-alerts")

    def test_without_clock_samples_the_start_time_places_it_and_it_says_so(self):
        directory = self.copy()
        os.remove(os.path.join(directory, "ros2", KEY + "-clock_samples.jsonl"))
        episode = episodes.load_episode(directory)
        self.assertIn("no clock samples", episode.problem)
        exact = episodes.load_episode(FROM_TRIGGER)
        self.assertAlmostEqual(episode.tracks[MID].times[0], exact.tracks[MID].times[0], delta=0.01)

    def test_a_recording_cut_short(self):
        directory = self.copy()
        path = os.path.join(directory, "ros2", KEY, KEY + "_0.mcap")
        with open(path, "rb") as handle:
            whole = handle.read()
        with open(path, "wb") as handle:
            handle.write(whole[: len(whole) // 2])
        episode = episodes.load_episode(directory)
        self.assertIn("ends early", episode.problem)
        self.assertTrue(0 < len(episode.tracks[MID].times) < 40)

    def test_a_broken_manifest(self):
        directory = self.copy()
        with open(os.path.join(directory, "manifest.json"), "w") as handle:
            handle.write("{")
        episode = episodes.load_episode(directory)
        self.assertIn("manifest.json could not be read", episode.problem)
        self.assertEqual(len(episode.tracks), 3)  # the readings are still there

    def test_a_recording_with_no_thermal_topics(self):
        directory = self.copy()
        records = build.schema(1, "std_msgs/msg/String") + build.channel(1, 1, "/chatter") + build.message(1, 0, 5, 5, b"x")
        with open(os.path.join(directory, "ros2", KEY, KEY + "_0.mcap"), "wb") as handle:
            handle.write(build.file(build.header(), build.chunk(records)))
        self.assertEqual(episodes.load_episode(directory).problem, "The recording holds no thermal topics.")

    def test_scalar_temperature_topics_are_tracks_too(self):
        directory = self.copy()
        wall = 1796259141_500_000_000
        records = build.schema(1, "sensor_msgs/msg/Temperature") + build.channel(1, 1, "/sensorlink/a/chip_temperature")
        records += build.message(1, 0, wall, wall, build.cdr_temperature(41.5))
        with open(os.path.join(directory, "ros2", KEY, KEY + "_0.mcap"), "wb") as handle:
            handle.write(build.file(build.header(), build.chunk(records)))
        track = episodes.load_episode(directory).tracks["/sensorlink/a/chip_temperature"]
        self.assertEqual(track.reading(0), ("temperature", 1, 1, [41.5]))

    def test_listing_skips_partial_downloads_and_strangers(self):
        self.copy("20261203T005221Z-b7884a44cdea58f7")
        self.copy("20261203T010000Z-aaaa.partial")
        os.makedirs(os.path.join(self.root, "notes"))
        os.makedirs(os.path.join(self.root, ".hidden"))
        with open(os.path.join(self.root, "readme.txt"), "w") as handle:
            handle.write("x")
        found = [os.path.basename(p) for p in episodes.list_episode_directories(self.root)]
        self.assertEqual(found, ["20261203T005221Z-b7884a44cdea58f7"])
        self.assertEqual(episodes.list_episode_directories(os.path.join(self.root, "missing")), [])

    def test_the_signature_changes_with_the_files(self):
        directory = self.copy()
        before = episodes.directory_signature(directory)
        with open(os.path.join(directory, "events.jsonl"), "a") as handle:
            handle.write(json.dumps({"episode_nanos": 1, "type": "event", "name": "x"}) + "\n")
        self.assertNotEqual(before, episodes.directory_signature(directory))


if __name__ == "__main__":
    unittest.main()
