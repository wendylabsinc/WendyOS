import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch
from types import SimpleNamespace
import numpy as np
from house.references import ReferenceBank
from house.landmarks import save

class ReferenceTests(unittest.TestCase):
    def test_rejected_reference_reports_matches_before_depth_filtering(self):
        # A reference below the PnP minimum still has useful diagnostic evidence.
        bank=ReferenceBank.__new__(ReferenceBank)
        query=dict(keypoints=np.arange(24,dtype=np.float32).reshape(12,2)*10)
        xyz=np.full((12,3),np.nan);xyz[:3]=np.eye(3)
        bank.views=[dict(xyz=xyz)]
        bank.manifest=dict(frame='scan',archive_sha256='scan-hash')
        bank.retrieval=SimpleNamespace(views=bank.views,rank=lambda _: [0])
        bank.engine=SimpleNamespace(device='cpu',extract=Mock(return_value=query),match=Mock())
        for raw in (0,5,12):
            bank.engine.match.return_value=(np.column_stack((np.arange(raw),np.arange(raw))),np.ones(raw))
            result=bank.infer_unlocked(np.zeros((100,100,3),np.uint8),None)
            self.assertEqual(result['raw_matches'],raw)
            self.assertEqual(result['depth_matches'],min(raw,3))
            self.assertEqual(result['matches'],min(raw,3))
            self.assertEqual(result['inliers'],0)
            self.assertEqual(len(result['candidates']),1)
            self.assertIsNone(result['pose'])
            if raw==12:self.assertIn('only 3 have reliable scan depth',result['reason'])

    def test_interrupted_job_and_failed_rebuild_preserve_active_bank(self):
        with tempfile.TemporaryDirectory() as folder:
            root=Path(folder);job=root/'old';job.mkdir();save(job/'status.json',dict(state='running'))
            bank=ReferenceBank('/missing-source',root)
            self.assertEqual(json.loads((job/'status.json').read_text())['state'],'interrupted')
            bank.views=[{'previous':True}];bank.manifest={'previous':True}
            with patch('house.references.NeuralMatcher',side_effect=ValueError('runtime unavailable')):
                bank.submit();bank.worker.join(3)
            self.assertEqual(bank.snapshot()['state'],'failed')
            self.assertEqual(bank.views,[{'previous':True}]);self.assertEqual(bank.manifest,{'previous':True})
            self.assertFalse((root/'active.json').exists())

    def test_busy_reference_service_rejects_submission_without_waiting(self):
        with tempfile.TemporaryDirectory() as folder:
            bank=ReferenceBank('/missing-source',folder)
            with bank.lock:
                with self.assertRaisesRegex(ValueError,'busy'):bank.submit()

if __name__=='__main__':unittest.main()
