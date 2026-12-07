import base64
import io
import json
from pathlib import Path
import struct
import sys
import unittest
import uuid
import zipfile
import hashlib
sys.path.insert(0,str(Path(__file__).resolve().parents[1]))
from site_archive import SiteArchive

def fixture(*,bad_hash=False,reference_path=None,gaussians=None):
    stream=io.BytesIO()
    with zipfile.ZipFile(stream,'w') as archive:
        archive.writestr('Room.usda','#usda 1.0\n'+('prepend references = @'+reference_path+'@' if reference_path else ''))
        if gaussians is not None:
            archive.writestr('Wendy/Appearance.usda', '#usda 1.0\n\ndef Scope "WendyAppearance" {\n    custom string gaussianXYZNormalSigmaRGBv1 = "'+base64.b64encode(gaussians).decode()+'"\n}\n')
    model=stream.getvalue();revision=str(uuid.uuid4()).upper()
    site={'id':str(uuid.uuid4()),'modelRevision':revision,'version':1,'name':'Fixture room','cameras':[],'metresPerModelUnit':1}
    reference={'version':1,'modelRevision':revision,'modelSHA256':'0'*64 if bad_hash else hashlib.sha256(model).hexdigest(),'frameCount':2,'capturedAt':100.,'landmarks':base64.b64encode(struct.pack('<131f',*([0.]*131))*120).decode()}
    metadata=json.dumps(site).encode();visual=json.dumps(reference).encode()
    return b'WENDYST2'+struct.pack('>III',len(metadata),len(model),len(visual))+metadata+model+visual

class SiteArchives(unittest.TestCase):
    def test_matching_metric_geometry_and_visual_reference_are_preserved_without_robot_pose(self):
        result=SiteArchive.decode(fixture());summary=result.summary()
        self.assertEqual(summary['reference_landmarks'],120);self.assertEqual(summary['reference_frames'],2)
        self.assertFalse(summary['navigation_ready']);self.assertIsNone(summary['robot_pose'])
        self.assertEqual(summary['saved_cameras'],0)
    def test_corruption_and_model_reference_mismatch_are_rejected(self):
        for data in [fixture()[:-1],fixture()+b'extra',fixture(bad_hash=True),b'WENDYST1'+fixture()[8:]]:
            with self.assertRaises(ValueError):SiteArchive.decode(data)
    def test_external_usd_references_cannot_escape_the_archive(self):
        for path in ['../outside.usda','/tmp/outside.usda','https://example.com/asset.usda','missing.usda']:
            with self.assertRaisesRegex(ValueError,'external_model_reference'):SiteArchive.decode(fixture(reference_path=path))
    def test_gaussian_color_is_read_from_nested_usdz_layer(self):
        packed=struct.pack('<3f3hH4B',1,2,3,0,32767,0,100,12,34,56,0)
        result=SiteArchive.decode(fixture(gaussians=packed))
        self.assertEqual(result.gaussians,packed)
        self.assertEqual(result.summary()['gaussian_splats'],1)
        self.assertEqual(SiteArchive.decode(fixture()).summary()['gaussian_splats'],0)
    def test_malformed_gaussian_geometry_is_rejected(self):
        for data in [b'bad',struct.pack('<3f3hH4B',float('nan'),2,3,0,32767,0,100,12,34,56,0),struct.pack('<3f3hH4B',1,2,3,0,0,0,100,12,34,56,0)]:
            with self.assertRaisesRegex(ValueError,'invalid_gaussian'):SiteArchive.decode(fixture(gaussians=data))
if __name__=='__main__':unittest.main()
