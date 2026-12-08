"""Frame-bound floor correspondence workflow; never enables robot motion."""
import hashlib
import json
import math
import os
from pathlib import Path
import tempfile
import time
import uuid
import numpy as np
from floor_calibration import FloorCalibration, project


def calibration_cloud(cloud, snapshot):
    """Express the frozen LiDAR samples in the map frame that will consume the fit."""
    basis = snapshot.get('calibration_basis')
    source_epoch = basis['source_map_epoch'] if basis else snapshot['map_epoch']
    if cloud['map_epoch'] != source_epoch:
        raise ValueError('The LiDAR map changed during capture. Start calibration again.')
    if basis is None:
        return cloud

    yaw = basis['yaw_rad']
    offset = np.asarray(basis['translation_xy_m'])
    c, s = math.cos(yaw), math.sin(yaw)
    rotation = np.array([[c, -s], [s, c]])
    points = np.array(cloud['points'], dtype=float)
    points[:, :2] = points[:, :2] @ rotation.T + offset
    points = points.round(3).tolist()

    pose = cloud['pose']
    x, y = rotation @ [pose['x'], pose['y']] + offset
    heading = pose['yaw_rad'] + yaw
    floor = cloud['floor']
    if floor is not None:
        a, b, height = floor['plane_z_ax_by_c']
        slopes = rotation @ [a, b]
        floor = {**floor, 'plane_z_ax_by_c': [*slopes.tolist(), float(height - slopes @ offset)]}
    summary = cloud['height_summary']
    low_obstacles = [{**column, 'xy_m': (rotation @ column['xy_m'] + offset).round(3).tolist()}
                     for column in summary['low_obstacles']]
    digest = hashlib.sha256(json.dumps(points, separators=(',', ':'), allow_nan=False).encode()).hexdigest()
    return {**cloud, 'map_epoch': snapshot['map_epoch'], 'points': points, 'floor': floor,
            'pose': {**pose, 'x': float(x), 'y': float(y), 'yaw_rad': math.atan2(math.sin(heading), math.cos(heading))},
            'height_summary': {**summary, 'low_obstacles': low_obstacles},
            'cloud_sha256': digest, 'source_cloud_sha256': cloud['cloud_sha256'],
            'calibration_basis': basis}


class CalibrationConsole:
    def __init__(self,directory,clock=time.monotonic,max_error_m=.15,ttl_s=900):
        self.directory=Path(directory);self.clock=clock;self.sessions={};self.max_error_m=max_error_m;self.ttl_s=ttl_s
    def start(self,camera_id,observation,cloud):
        if cloud.get('floor') is None:raise ValueError('A supported floor estimate is required')
        image=observation['image']
        if observation['camera_id']!=camera_id or image.get('width',0)<1 or image.get('height',0)<1:raise ValueError('Invalid calibration image')
        self.sessions={k:v for k,v in self.sessions.items() if self.clock()-v['created']<self.ttl_s}
        if len(self.sessions)>=8:self.sessions.pop(next(iter(self.sessions)))
        session={'session_id':str(uuid.uuid4()),'camera_id':camera_id,'frame_id':observation['frame_id'],'source_sha256':observation['source_sha256'],'map_epoch':cloud['map_epoch'],'image_size':[image['width'],image['height']],'image':image,'cloud':cloud,'created':self.clock()}
        self.sessions[session['session_id']]=session
        return {k:v for k,v in session.items() if k!='created'}
    def fit(self,data,epoch,basis=None):
        if set(data)-{'session_id','fit_points','check_points','activate'}:raise ValueError('Unexpected calibration fields')
        session=self.sessions.get(data.get('session_id'))
        if not session or self.clock()-session['created']>self.ttl_s:raise ValueError('Calibration snapshot expired; start again')
        if epoch!=session['map_epoch']:raise ValueError('Map changed; start calibration again')
        if basis!=session['cloud'].get('calibration_basis'):
            raise ValueError('Map placement changed; start calibration again')
        fit=data.get('fit_points',[]);checks=data.get('check_points',[])
        if not isinstance(fit,list) or not isinstance(checks,list) or len(fit)>64 or len(checks)>32:raise ValueError('Invalid correspondence count')
        cloud=session['cloud'];xyz=np.asarray(cloud['points'],dtype=float)[:,:3];plane=np.asarray(cloud['floor']['plane_z_ax_by_c'])
        # Clicked points must be actual near-floor LiDAR samples, not wall pixels
        # projected to XY or invented coordinates. Keep a sampling error budget.
        source_error=max(.06,float(cloud['floor']['rms_m'])*2)
        rows=[]
        for group in (fit,checks):
            converted=[]
            for row in group:
                if not isinstance(row,dict) or set(row)!={'pixel','map_xyz_m'}:raise ValueError('Choose an image pixel and matching LiDAR floor point')
                point=np.asarray(row['map_xyz_m'],dtype=float)
                if point.shape!=(3,) or not np.isfinite(point).all():raise ValueError('Invalid LiDAR point')
                if np.min(np.linalg.norm(xyz-point,axis=1))>.005:raise ValueError('Point does not belong to the calibration cloud')
                if abs(point[2]-np.r_[point[:2],1]@plane)>.07:raise ValueError('Choose a floor point, not a wall or raised object')
                converted.append({'pixel':row['pixel'],'map_xy_m':point[:2].tolist()})
            rows.append(converted)
        value={'version':1,'camera_id':session['camera_id'],'map_epoch':epoch,'image_size':session['image_size'],'fit_points':rows[0],'check_points':rows[1],
               'source_uncertainty_m':source_error,'provenance':{'method':'operator-matched camera pixels / LiDAR floor samples','frame_id':session['frame_id'],'source_sha256':session['source_sha256'],'cloud_sha256':cloud['cloud_sha256'],'floor':cloud['floor'],'independent_checks':'operator-selected separate landmarks; not external survey truth'}}
        if basis is not None:
            value['registration_uncertainty_m'] = basis['uncertainty_m']
            value['provenance']['calibration_basis'] = basis
            value['provenance']['source_cloud_sha256'] = cloud['source_cloud_sha256']
        calibration=FloorCalibration(value,max_error_m=self.max_error_m)
        errors=[]
        for row in rows[1]:
            estimate=project(calibration.matrix,np.asarray([row['pixel']]))[0]
            errors.append({'pixel':row['pixel'],'map_xy_m':row['map_xy_m'],'predicted_xy_m':estimate.tolist(),'error_m':float(np.linalg.norm(estimate-row['map_xy_m']))})
        report={'camera_id':session['camera_id'],'map_epoch':epoch,'calibration_id':calibration.identity,'max_error_m':calibration.error_m,'source_uncertainty_m':source_error+calibration.registration_uncertainty_m,'coverage_pixels':calibration.coverage,'checks':errors,'active':False,'interpretation':'Floor objects inside checked coverage only; camera mounting changes require recalibration.'}
        return calibration,value,report
    def persist(self,value):
        self.directory.mkdir(parents=True,exist_ok=True)
        fd,tmp=tempfile.mkstemp(dir=self.directory,prefix='.calibration-')
        try:
            with os.fdopen(fd,'w') as f:json.dump(value,f,allow_nan=False)
            os.replace(tmp,self.directory/(value['camera_id']+'.json'))
        finally:
            if os.path.exists(tmp):os.unlink(tmp)
