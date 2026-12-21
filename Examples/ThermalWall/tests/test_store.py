import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import store

RULE = {
    "id": "abc12345",
    "sensor": "/sensorlink/a/thermal",
    "metric": "max",
    "comparison": "above",
    "threshold": 30.0,
    "hold_seconds": 5.0,
    "recipient": "Dana",
    "enabled": True,
}


class StoreTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.dir = os.path.join(self.tmp.name, "state")

    def test_missing_file_is_an_empty_wall(self):
        opened = store.Store(self.dir)
        self.assertEqual(opened.load(), ([], {}))
        self.assertIsNone(opened.load_problem)

    def test_round_trip(self):
        names = {"/sensorlink/a/thermal": "Oven · left"}
        store.Store(self.dir).save([RULE], names)
        self.assertEqual(store.Store(self.dir).load(), ([RULE], names))
        self.assertEqual(os.listdir(self.dir), [store.FILE_NAME])  # no temporary file left

    def test_unreadable_file_is_set_aside_not_overwritten(self):
        os.makedirs(self.dir)
        path = os.path.join(self.dir, store.FILE_NAME)
        with open(path, "w") as handle:
            handle.write("{not json")
        opened = store.Store(self.dir)
        with self.assertLogs("thermalwall.store", level="ERROR"):
            self.assertEqual(opened.load(), ([], {}))
        self.assertIn("is not valid JSON", opened.load_problem)
        with open(path + ".unreadable") as handle:
            self.assertEqual(handle.read(), "{not json")

    def test_an_invalid_stored_rule_is_dropped(self):
        os.makedirs(self.dir)
        bad = dict(RULE, id="bad00000", metric="median")
        with open(os.path.join(self.dir, store.FILE_NAME), "w") as handle:
            json.dump({"version": 1, "rules": [bad, RULE, "nonsense"], "names": {"/a": "", "/b": "B"}}, handle)
        with self.assertLogs("thermalwall.store", level="WARNING"):
            loaded_rules, names = store.Store(self.dir).load()
        self.assertEqual(loaded_rules, [RULE])
        self.assertEqual(names, {"/b": "B"})


if __name__ == "__main__":
    unittest.main()
