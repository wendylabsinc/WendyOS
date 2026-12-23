import json
from pathlib import Path
import tempfile
import unittest
import numpy as np
from observation_diagnostics import ObservationDiagnostics, containment


class DiagnosticsTests(unittest.TestCase):
    def test_bounded_capture_preserves_points_and_records_rejections(self):
        with tempfile.TemporaryDirectory() as root:
            d = ObservationDiagnostics('episode', True, Path(root))
            points = np.array([[.4,.4,0.],[-.4,-.4,0.],[1,1,1.]])
            for i in range(20):
                d.accept(dict(points=points, odom=[0,0,0], height=.3, up=1., neutral=True, stamp=float(i)), .1, .02)
            d.reject('stale_cloud', cloud_age_s=.6);d.save()
            self.assertEqual(len(d.artifacts), 8)
            with np.load(d.artifacts[0]['path']) as f:np.testing.assert_allclose(f['points'],points)
            self.assertEqual(d.report()['counts']['stale_cloud'], 1)
            self.assertEqual(json.loads((Path(root)/'episode/diagnostics.json').read_text())['counts']['accepted_cloud'],20)
    def test_containment_never_claims_localization_or_physical_stop(self):
        r=dict(command_transport=dict(motion_delivered=0,expired=1,stops_delivered=1))
        result=containment(r, True)
        self.assertEqual(result['outcome'],'contained_without_motion_commands')
        self.assertFalse(result['physical_stop_verified'])
        r['command_transport']['motion_delivered']=1
        self.assertEqual(containment(r,True)['outcome'],'requires_stop_measurement')
    def test_path_escape_rejected(self):
        with self.assertRaises(ValueError):ObservationDiagnostics('../escape',True)
