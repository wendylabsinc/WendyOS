"""Bounded reader for Wendy WENDYST2 exports; never activates geometry or motion.

Format source: WendyOS SiteArchive.swift / SiteVisualMap.swift at
6a47cec383dfd338263fe4f31d546c21adc9bb10. USD scene composition is delegated to
the optional, pinned usd-core library by the import CLI, never approximated here.
"""
from array import array
import base64
from dataclasses import dataclass
from datetime import datetime, timezone
import hashlib
import io
import json
import math
from pathlib import Path, PurePosixPath
import re
import struct
import sys
import uuid
import zipfile

MAX_MODEL=128*1024*1024
MAX_MAP=12*1024*1024

@dataclass
class SiteArchive:
    site: dict
    model: bytes
    reference: dict
    landmarks: bytes
    archive_sha256: str
    gaussians: bytes = b''

    @classmethod
    def read(cls,path):
        path=Path(path)
        if path.stat().st_size>MAX_MODEL+MAX_MAP+1048576+20:raise ValueError('site_archive_too_large')
        return cls.decode(path.read_bytes())

    @classmethod
    def decode(cls,data):
        if len(data)<20 or data[:8]!=b'WENDYST2':raise ValueError('expected_WENDYST2_archive')
        manifest_size,model_size,map_size=struct.unpack('>III',data[8:20])
        if not 0<manifest_size<=1048576 or not 0<model_size<=MAX_MODEL or not 0<map_size<=MAX_MAP or len(data)!=20+manifest_size+model_size+map_size:
            raise ValueError('invalid_site_archive_lengths')
        start=20+manifest_size;end=start+model_size
        site=json.loads(data[20:start]);model=data[start:end];reference=json.loads(data[end:])
        if site.get('version')!=1 or not isinstance(site.get('name'),str) or not 0<len(site['name'])<=256 or not isinstance(site.get('cameras'),list):raise ValueError('invalid_site_manifest')
        for key in ('id','modelRevision'):uuid.UUID(site[key])
        scale=site.get('metresPerModelUnit')
        if isinstance(scale,bool) or not isinstance(scale,(int,float)) or not math.isfinite(scale) or not .001<=scale<=1000:raise ValueError('invalid_site_metric_scale')
        if reference.get('version')!=1 or reference.get('modelRevision')!=site['modelRevision'] or hashlib.sha256(model).hexdigest()!=reference.get('modelSHA256'):raise ValueError('visual_reference_model_mismatch')
        if type(reference.get('frameCount')) is not int or not 1<=reference['frameCount']<=200:raise ValueError('invalid_reference_frame_count')
        captured=reference.get('capturedAt')
        if isinstance(captured,bool) or not isinstance(captured,(int,float)) or not math.isfinite(captured):raise ValueError('invalid_reference_timestamp')
        landmarks=base64.b64decode(reference['landmarks'],validate=True)
        if len(landmarks)%524 or not 120<=len(landmarks)//524<=12000:raise ValueError('invalid_reference_landmark_count')
        values=array('f');values.frombytes(landmarks)
        if sys.byteorder!='little':values.byteswap()
        if any(not math.isfinite(v) or (abs(v)>1000 if i%131<3 else not 0<=v<=512) for i,v in enumerate(values)):raise ValueError('invalid_reference_landmarks')
        cls.validate_model_assets(model)
        return cls(site,model,reference,landmarks,hashlib.sha256(data).hexdigest(),cls.read_gaussians(model))

    @staticmethod
    def read_gaussians(model):
        # SiteGaussianLayer packs captured appearance inside the USDZ, separate
        # from the SIFT visual map. A generic USD scene reader ignores this layer.
        with zipfile.ZipFile(io.BytesIO(model)) as archive:
            name='Wendy/Appearance.usda'
            if name not in archive.namelist():return b''
            raw=archive.read(name)
        prefix=b'#usda 1.0\n\ndef Scope "WendyAppearance" {\n    custom string gaussianXYZNormalSigmaRGBv1 = "'
        suffix=b'"\n}\n'
        if not raw.startswith(prefix) or not raw.endswith(suffix) or len(raw)>len(prefix)+len(suffix)+100000*32:
            raise ValueError('invalid_gaussian_layer')
        packed=base64.b64decode(raw[len(prefix):-len(suffix)],validate=True)
        if not packed or len(packed)%24 or len(packed)//24>100000:
            raise ValueError('invalid_gaussian_records')
        for x,y,z,nx,ny,nz,sigma,r,g,b,padding in struct.iter_unpack('<3f3hH4B',packed):
            normal=math.sqrt(nx*nx+ny*ny+nz*nz)/32767
            if not all(math.isfinite(v) for v in (x,y,z)) or x*x+y*y+z*z>=1000000 or not .99<=normal<=1.01 or not 10<=sigma<=2000:
                raise ValueError('invalid_gaussian_record')
        return packed

    @staticmethod
    def validate_model_assets(model):
        if not model.startswith(b'PK\x03\x04'):raise ValueError('expected_USDZ_model')
        with zipfile.ZipFile(io.BytesIO(model)) as archive:
            members=archive.infolist();names={i.filename for i in members}
            if len(names)!=len(members) or not 1<=len(members)<=2048 or sum(i.file_size for i in members)>MAX_MODEL:raise ValueError('invalid_model_assets')
            for entry in members:
                path=PurePosixPath(entry.filename)
                if path.is_absolute() or '..' in path.parts or '\\' in entry.filename or entry.flag_bits&1 or entry.file_size>16*1024*1024:raise ValueError('unsafe_model_asset')
                # Only self-contained text USDA exports are supported by this importer.
                if path.suffix!='.usda':raise ValueError('unsupported_model_asset')
                raw=archive.read(entry);text=raw.decode('utf8')
                for ref in re.findall(r'@([^@]+)@',text):
                    target=path.parent/PurePosixPath(ref)
                    if PurePosixPath(ref).is_absolute() or '..' in target.parts or '\\' in ref or str(target) not in names:raise ValueError('external_model_reference')

    def summary(self):
        return {'site_id':self.site['id'].lower(),'model_revision':self.site['modelRevision'].lower(),
                'name':self.site['name'],'archive_sha256':self.archive_sha256,
                'model_sha256':self.reference['modelSHA256'],'model_bytes':len(self.model),
                'metres_per_model_unit':self.site['metresPerModelUnit'],
                'reference_frames':self.reference['frameCount'],'reference_landmarks':len(self.landmarks)//524,
                'gaussian_splats':len(self.gaussians)//24,
                'reference_captured_at':datetime.fromtimestamp(self.reference['capturedAt']+978307200,timezone.utc).isoformat(),
                'saved_cameras':len(self.site['cameras']),
                'camera_sources':[{k:c[k] for k in ('name','sourceID','gatewayID') if k in c}
                                  for c in self.site['cameras'] if isinstance(c,dict)],
                'coordinate_frame':self.site['id'].lower()+'/'+self.site['modelRevision'].lower(),
                'robot_pose':None,'navigation_ready':False}

_PREVIEW_CACHE={}

def read_previews(directory):
    """Read only locally imported previews; never use them as live occupancy.

    The map page asks for these every few seconds. Each file is parsed again only
    when its size or modification time changes, and callers get their own copy."""
    previews=[]
    for path in sorted(Path(directory).glob('*/preview.json'))[:16]:
        stat=path.stat()
        if stat.st_size>2_000_000:continue
        key=(str(path),stat.st_size,stat.st_mtime_ns)
        cached=_PREVIEW_CACHE.get(str(path))
        if cached and cached[0]==key:
            text=cached[1]
        else:
            text=path.read_text();_PREVIEW_CACHE[str(path)]=(key,text)
        data=json.loads(text)
        if data.get('schema')=='wendy.site-preview.v1' and data.get('robot_pose') is None and data.get('navigation_ready') is False:
            previews.append(data)
    return previews
