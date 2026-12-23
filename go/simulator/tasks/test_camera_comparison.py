import copy
import json
from pathlib import Path
import tempfile
import unittest

from camera_comparison import compare, read


class ComparisonTests(unittest.TestCase):
    def test_select_estimator_from_interleaved_matrix(self):
        rows = [self.row(), self.row()]
        for row, estimator in zip(rows, ('multiview', 'refined')):
            row['case']['suite'] = 'paired'
            row['case']['options']['estimator'] = estimator
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'results.jsonl'
            path.write_text(''.join(json.dumps(row) + '\n' for row in rows))
            self.assertEqual(read(path, 'paired', 'refined'), rows[1:])
            self.assertEqual(read(path, 'other', 'refined'), [])
            self.assertEqual(read(path, None), rows)

    def row(self):
        return dict(case=dict(robot='g1', seed=1, options=dict(placement='wall', fov_knowledge='unknown', hfov_deg=68, noise='baseline')),
            room_revision='room', result=dict(success=False, confident=False, query_pixels_sha256='same-pixels'))

    def test_confident_wrong_is_not_hidden_by_abstentions(self):
        old = self.row()
        new = copy.deepcopy(old)
        new['result']['confident'] = True
        report = compare([old], [new])
        self.assertEqual(report['candidate']['confident_wrong'], 1)
        self.assertEqual(report['transitions'], {'abstained -> confident_wrong': 1})

    def test_missing_cases_and_changed_images_are_rejected(self):
        old = self.row()
        with self.assertRaises(ValueError):
            compare([old], [])
        new = copy.deepcopy(old)
        new['result']['query_pixels_sha256'] = 'different-pixels'
        with self.assertRaises(ValueError):
            compare([old], [new])

    def test_setup_failure_stays_in_denominator(self):
        old = self.row()
        new = copy.deepcopy(old)
        new['result'] = dict(success=False, failure_kind='setup_failed')
        report = compare([old], [new])
        self.assertEqual(report['trials_per_estimator'], 1)
        self.assertEqual(report['candidate']['setup_failed'], 1)
        self.assertEqual(report['pairs_without_both_pixel_hashes'], 1)


if __name__ == '__main__':
    unittest.main()
