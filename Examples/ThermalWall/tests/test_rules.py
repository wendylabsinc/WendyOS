import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import rules


class FakeSensor:
    """What the engine reads of a sensors.SensorView."""

    def __init__(self, sensor_id, maximum=None, average=None, minimum=None, usable=True):
        self.id = sensor_id
        self.usable = usable
        self.stats = None if maximum is None else {"max": maximum, "average": average or maximum, "min": minimum or maximum}


def rule(rule_id="r1", **overrides):
    fields = {
        "sensor": "/sensorlink/a/thermal",
        "metric": "max",
        "comparison": "above",
        "threshold": 30.0,
        "hold_seconds": 5.0,
        "recipient": "Dana",
        "enabled": True,
    }
    fields.update(overrides)
    parsed = rules.parse_rule(fields)
    parsed["id"] = rule_id
    return parsed


class ParseRule(unittest.TestCase):
    def good(self, **overrides):
        payload = {
            "sensor": "*",
            "metric": "max",
            "comparison": "above",
            "threshold": 30,
            "hold_seconds": 0,
            "recipient": "  Dana   Smith ",
        }
        payload.update(overrides)
        return payload

    def test_canonical_form(self):
        parsed = rules.parse_rule(self.good())
        self.assertEqual(
            parsed,
            {
                "sensor": "*",
                "metric": "max",
                "comparison": "above",
                "threshold": 30.0,
                "hold_seconds": 0.0,
                "recipient": "Dana Smith",
                "enabled": True,
            },
        )

    def assert_rejected(self, payload, fragment):
        with self.assertRaises(rules.ValidationError) as raised:
            rules.parse_rule(payload)
        self.assertIn(fragment, str(raised.exception))

    def test_rejections(self):
        self.assert_rejected([], "JSON object")
        self.assert_rejected(self.good(metric="median"), "metric must be one of")
        self.assert_rejected(self.good(comparison="equals"), "comparison must be one of")
        self.assert_rejected(self.good(threshold="30"), "threshold must be a number")
        self.assert_rejected(self.good(threshold=True), "threshold must be a number")
        self.assert_rejected(self.good(threshold=float("nan")), "finite")
        self.assert_rejected(self.good(threshold=-300), "threshold must be between")
        self.assert_rejected(self.good(hold_seconds=-1), "hold_seconds must be between")
        self.assert_rejected(self.good(hold_seconds=None), "hold_seconds must be a number")
        self.assert_rejected(self.good(recipient="   "), "recipient")
        self.assert_rejected(self.good(recipient="x" * 121), "at most 120")
        self.assert_rejected(self.good(sensor=""), "sensor must be")
        self.assert_rejected(self.good(sensor="camera 4"), 'starting with "/"')
        self.assert_rejected(self.good(enabled="yes"), "enabled must be true or false")
        self.assert_rejected(self.good(colour="red"), "unknown field: colour")
        missing = self.good()
        del missing["metric"]
        self.assert_rejected(missing, "metric must be one of")


class Describe(unittest.TestCase):
    def test_one_sensor_with_hold(self):
        self.assertEqual(
            rules.describe(rule(), "Camera 4"),
            "If the maximum of Camera 4 is above 30.0 °C for 5 s, alert Dana",
        )

    def test_any_sensor_without_hold(self):
        text = rules.describe(rule(sensor="*", metric="average", comparison="below", threshold=4, hold_seconds=0), "x")
        self.assertEqual(text, "If the average of any sensor is below 4.0 °C, alert Dana")

    def test_minimum_and_fractional_hold(self):
        text = rules.describe(rule(metric="min", hold_seconds=2.5), "Oven")
        self.assertEqual(text, "If the minimum of Oven is above 30.0 °C for 2.5 s, alert Dana")


class Engine(unittest.TestCase):
    SENSOR = "/sensorlink/a/thermal"

    def setUp(self):
        self.engine = rules.RuleEngine()

    def step(self, rule_list, now, *sensor_list):
        return self.engine.evaluate(rule_list, sensor_list, now)

    def test_fires_only_after_the_hold_time(self):
        rs = [rule()]
        self.assertEqual(self.step(rs, 0.0, FakeSensor(self.SENSOR, 31.0)), [])
        self.assertEqual(self.step(rs, 4.9, FakeSensor(self.SENSOR, 31.0)), [])
        fired = self.step(rs, 5.0, FakeSensor(self.SENSOR, 32.5))
        self.assertEqual(len(fired), 1)
        self.assertEqual(fired[0].rule["id"], "r1")
        self.assertEqual(fired[0].sensor.id, self.SENSOR)
        self.assertEqual(fired[0].value, 32.5)

    def test_zero_hold_fires_at_once(self):
        self.assertEqual(len(self.step([rule(hold_seconds=0)], 0.0, FakeSensor(self.SENSOR, 31.0))), 1)

    def test_fires_once_while_the_condition_lasts(self):
        rs = [rule(hold_seconds=0)]
        self.assertEqual(len(self.step(rs, 0.0, FakeSensor(self.SENSOR, 31.0))), 1)
        for now in (1.0, 2.0, 60.0):
            self.assertEqual(self.step(rs, now, FakeSensor(self.SENSOR, 40.0)), [])
        self.assertEqual(self.engine.firing(), {("r1", self.SENSOR)})

    def test_rearms_when_the_condition_ends(self):
        rs = [rule(hold_seconds=1)]
        self.step(rs, 0.0, FakeSensor(self.SENSOR, 31.0))
        self.assertEqual(len(self.step(rs, 1.0, FakeSensor(self.SENSOR, 31.0))), 1)
        self.assertEqual(self.step(rs, 2.0, FakeSensor(self.SENSOR, 29.0)), [])
        self.assertEqual(self.engine.firing(), set())
        self.assertEqual(self.step(rs, 3.0, FakeSensor(self.SENSOR, 31.0)), [])
        self.assertEqual(len(self.step(rs, 4.0, FakeSensor(self.SENSOR, 31.0))), 1)

    def test_a_dip_restarts_the_hold(self):
        rs = [rule(hold_seconds=5)]
        self.step(rs, 0.0, FakeSensor(self.SENSOR, 31.0))
        self.step(rs, 3.0, FakeSensor(self.SENSOR, 29.0))
        self.assertEqual(self.step(rs, 5.0, FakeSensor(self.SENSOR, 31.0)), [])
        self.assertEqual(self.step(rs, 9.9, FakeSensor(self.SENSOR, 31.0)), [])
        self.assertEqual(len(self.step(rs, 10.0, FakeSensor(self.SENSOR, 31.0))), 1)

    def test_the_threshold_itself_is_not_above(self):
        self.assertEqual(self.step([rule(hold_seconds=0)], 0.0, FakeSensor(self.SENSOR, 30.0)), [])

    def test_below_and_other_metrics(self):
        rs = [rule(metric="min", comparison="below", threshold=5, hold_seconds=0)]
        self.assertEqual(self.step(rs, 0.0, FakeSensor(self.SENSOR, 30.0, 20.0, 6.0)), [])
        fired = self.step(rs, 1.0, FakeSensor(self.SENSOR, 30.0, 20.0, 4.0))
        self.assertEqual(fired[0].value, 4.0)
        rs = [rule("r2", metric="average", threshold=25, hold_seconds=0)]
        self.assertEqual(self.step(rs, 0.0, FakeSensor(self.SENSOR, 40.0, 24.0, 20.0)), [])
        self.assertEqual(len(self.step(rs, 1.0, FakeSensor(self.SENSOR, 40.0, 26.0, 20.0))), 1)

    def test_a_stale_sensor_never_fires(self):
        rs = [rule(hold_seconds=0)]
        stale = FakeSensor(self.SENSOR, 99.0, usable=False)
        for now in (0.0, 10.0, 100.0):
            self.assertEqual(self.step(rs, now, stale), [])

    def test_an_unsupported_sensor_never_fires(self):
        unsupported = FakeSensor(self.SENSOR, usable=False)  # no stats at all
        self.assertEqual(self.step([rule(hold_seconds=0)], 0.0, unsupported), [])

    def test_a_stale_sensor_never_rearms(self):
        rs = [rule(hold_seconds=0)]
        self.assertEqual(len(self.step(rs, 0.0, FakeSensor(self.SENSOR, 31.0))), 1)
        # The sensor goes quiet; its last numbers say nothing about now.
        self.assertEqual(self.step(rs, 10.0, FakeSensor(self.SENSOR, 20.0, usable=False)), [])
        self.assertEqual(self.engine.firing(), {("r1", self.SENSOR)})
        # Back and still hot: this is the same excursion, not a new alert.
        self.assertEqual(self.step(rs, 20.0, FakeSensor(self.SENSOR, 31.0)), [])

    def test_a_stale_spell_drops_a_pending_hold(self):
        rs = [rule(hold_seconds=5)]
        self.step(rs, 0.0, FakeSensor(self.SENSOR, 31.0))
        self.step(rs, 3.0, FakeSensor(self.SENSOR, 31.0, usable=False))
        # Hot again at 6 s, but the hold was not observed through the gap.
        self.assertEqual(self.step(rs, 6.0, FakeSensor(self.SENSOR, 31.0)), [])
        self.assertEqual(len(self.step(rs, 11.0, FakeSensor(self.SENSOR, 31.0))), 1)

    def test_any_sensor_tracks_each_sensor_on_its_own(self):
        rs = [rule(sensor="*", hold_seconds=0)]
        a, b, c = "/s/a", "/s/b", "/s/c"
        fired = self.step(rs, 0.0, FakeSensor(a, 31.0), FakeSensor(b, 20.0), FakeSensor(c, 35.0))
        self.assertEqual(sorted(f.sensor.id for f in fired), [a, c])
        # b heats up later: it fires; a and c do not fire again.
        fired = self.step(rs, 1.0, FakeSensor(a, 31.0), FakeSensor(b, 31.0), FakeSensor(c, 35.0))
        self.assertEqual([f.sensor.id for f in fired], [b])
        # a cools and reheats: only a rearms and fires.
        self.step(rs, 2.0, FakeSensor(a, 20.0), FakeSensor(b, 31.0), FakeSensor(c, 35.0))
        fired = self.step(rs, 3.0, FakeSensor(a, 31.0), FakeSensor(b, 31.0), FakeSensor(c, 35.0))
        self.assertEqual([f.sensor.id for f in fired], [a])

    def test_a_rule_for_one_sensor_ignores_the_others(self):
        rs = [rule(hold_seconds=0)]
        self.assertEqual(self.step(rs, 0.0, FakeSensor("/sensorlink/b/thermal", 99.0)), [])

    def test_a_disabled_rule_does_nothing_and_starts_over(self):
        on, off = rule(hold_seconds=0), rule(hold_seconds=0, enabled=False)
        self.assertEqual(self.step([off], 0.0, FakeSensor(self.SENSOR, 31.0)), [])
        self.assertEqual(len(self.step([on], 1.0, FakeSensor(self.SENSOR, 31.0))), 1)
        self.step([off], 2.0, FakeSensor(self.SENSOR, 31.0))
        self.assertEqual(self.engine.firing(), set())
        self.assertEqual(len(self.step([on], 3.0, FakeSensor(self.SENSOR, 31.0))), 1)

    def test_forget_rule(self):
        rs = [rule(hold_seconds=0)]
        self.step(rs, 0.0, FakeSensor(self.SENSOR, 31.0))
        self.engine.forget_rule("r1")
        self.assertEqual(self.engine.firing(), set())


if __name__ == "__main__":
    unittest.main()
