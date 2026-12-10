"""Operator camera pins and map display. Pins never calibrate object depth."""
import base64
import hashlib
import io
import json
import math
import os
from pathlib import Path
import tempfile
import time
import numpy as np
from PIL import Image,ImageDraw


def site_mounts(records, sites):
    """Select operator mount points for the exact imported scan revisions."""
    if not isinstance(records, dict):
        return {}
    keys = ('site_id', 'model_revision', 'model_sha256')
    identities = {tuple(site[key] for key in keys) for site in sites
                  if all(isinstance(site.get(key), str) for key in keys)}
    mounts = {}
    for camera_id, record in records.items():
        if not isinstance(record, dict):
            continue
        identity = tuple(record.get(key) for key in keys)
        if not all(isinstance(value, str) for value in identity) or identity not in identities:
            continue
        position = record.get('position_m')
        if not isinstance(position, list) or len(position) != 3 or not all(
            type(value) in (int, float) and -100 < value < 100 for value in position
        ):
            continue
        mounts[camera_id] = {'frame': 'site', **dict(zip(keys, identity)), 'position_m': position}
    return mounts


def overview(data):
    if data.get('schema')!='wendy.go2-map.v1':raise ValueError('Unknown map schema')
    g=data['grid'];raw=base64.b64decode(g['data'],validate=True)
    if g['encoding']!='base64-uint8-x-major' or g['width']!=320 or g['height']!=320 or len(raw)!=102400 or hashlib.sha256(raw).hexdigest()!=g['sha256']:raise ValueError('Map integrity mismatch')
    grid=np.frombuffer(raw,dtype=np.uint8).reshape(320,320)
    if np.any(grid>2):raise ValueError('Invalid grid')
    pose=data['pose'];res=g['resolution_m'];origin=g['origin_xy_m']
    known=np.argwhere(grid!=0)
    if len(known):lo=np.maximum(0,known.min(axis=0)-14);hi=np.minimum(320,known.max(axis=0)+15)
    else:lo=np.array([120,120]);hi=np.array([200,200])
    # A square viewport keeps metric X/Y scale equal.
    side=int(max(hi-lo));center=(hi+lo)/2;lo=np.maximum(0,np.minimum(320-side,np.floor(center-side/2))).astype(int);hi=lo+side
    palette=np.array([[38,47,60],[220,229,235],[223,103,96]],dtype=np.uint8)
    image=Image.fromarray(np.flipud(palette[grid[lo[0]:hi[0],lo[1]:hi[1]]].transpose(1,0,2))).resize((800,800),Image.Resampling.NEAREST)
    bounds=[origin[0]+lo[0]*res,origin[1]+lo[1]*res,origin[0]+hi[0]*res,origin[1]+hi[1]*res]
    draw=ImageDraw.Draw(image)
    def px(x,y):return ((x-bounds[0])/(bounds[2]-bounds[0])*800,800-(y-bounds[1])/(bounds[3]-bounds[1])*800)
    p=px(pose['x'],pose['y']);q=px(pose['x']+.55*math.cos(pose['yaw_rad']),pose['y']+.55*math.sin(pose['yaw_rad']))
    draw.ellipse((p[0]-7,p[1]-7,p[0]+7,p[1]+7),fill='#e8b64d');draw.line((p,q),fill='#e8b64d',width=5)
    # Metric scale independent of the current crop.
    a=px(bounds[0]+.3,bounds[1]+.35);b=px(bounds[0]+1.3,bounds[1]+.35);draw.line((a,b),fill='white',width=4);draw.text((a[0],a[1]-16),'1 m',fill='white',stroke_width=1,stroke_fill='#111827')
    buf=io.BytesIO();image.save(buf,'JPEG',quality=90)
    return {'map_epoch':data['map_epoch'],'scan_id':data['scan_id'],'age_s':data['age_s'],'stale':not isinstance(data['age_s'],(int,float)) or data['age_s']>.5,'pose':pose,'bounds_xy_m':bounds,'image':{'mime':'image/jpeg','data_url':'data:image/jpeg;base64,'+base64.b64encode(buf.getvalue()).decode()},'heading_status':'Hesai heading; camera-to-body calibration separate'}


class Placements:
    def __init__(self,path,cameras):self.path=Path(path);self.cameras=cameras
    def load(self):
        if not self.path.exists():return {}
        data=json.loads(self.path.read_text())
        if data.get('version')!=1 or not isinstance(data.get('placements'),dict):raise ValueError('Invalid placements file')
        return data['placements']
    def save(self,data,map_state):
        allowed={'camera_id','map_epoch','x_m','y_m','yaw_deg','height_m','z_m','placement_basis'}
        if not isinstance(data,dict) or set(data)-allowed or data.get('camera_id') not in self.cameras:raise ValueError('Choose a registered camera')
        if map_state.get('stale') or data.get('map_epoch')!=map_state['map_epoch']:raise ValueError('Map changed or is stale; refresh before saving')
        for key,low,high in [('x_m',-16,16),('y_m',-16,16),('yaw_deg',0,360)]:
            value=data.get(key)
            if isinstance(value,bool) or not isinstance(value,(int,float)) or not math.isfinite(value) or not low<=value<=high:raise ValueError('Invalid '+key)
        height=data.get('height_m')
        if height is not None and (isinstance(height,bool) or not isinstance(height,(int,float)) or not math.isfinite(height) or not .1<=height<=10):raise ValueError('Height must be .1–10 metres')
        z=data.get('z_m')
        if z is not None and (isinstance(z,bool) or not isinstance(z,(int,float)) or not math.isfinite(z) or not -10<=z<=10):raise ValueError('Invalid map Z')
        if data.get('placement_basis') not in (None,'floor-reference','lidar-point'):raise ValueError('Invalid placement basis')
        if data.get('placement_basis')=='lidar-point' and z is None:raise ValueError('LiDAR placement needs map Z')
        saved={**data,'room_id':self.cameras[data['camera_id']]['room_id'],'source':'operator-map-placement','calibration_status':'position and heading reference only; no image-to-floor calibration','updated_at_unix':time.time()}
        placements=self.load();placements[data['camera_id']]=saved
        self.path.parent.mkdir(parents=True,exist_ok=True)
        fd,tmp=tempfile.mkstemp(dir=self.path.parent,prefix='.placements-')
        try:
            with os.fdopen(fd,'w') as f:json.dump({'version':1,'placements':placements},f,allow_nan=False)
            os.replace(tmp,self.path)
        finally:
            if os.path.exists(tmp):os.unlink(tmp)
        return saved
