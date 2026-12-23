"""Operator-paired camera pixels / immutable site floor. No robot APIs."""
import hashlib
import base64
import json
import os
from pathlib import Path
import tempfile
import time
import uuid

import numpy as np
from floor_calibration import FloorCalibration
from reference_map import digest
from landmark_fit import compare_models, image_points, map_points


class SiteFloorEditor:
    def __init__(self, preview_path, directory, camera_id, *, clock=time.monotonic):
        self.preview_path=Path(preview_path);self.directory=Path(directory);self.camera_id=camera_id;self.clock=clock
        self.preview=json.loads(self.preview_path.read_text());self.preview_sha256=digest(self.preview)
        if self.preview.get('schema')!='wendy.site-preview.v1':raise ValueError('Invalid reference map')
        self.reference={k:self.preview[k] for k in ('site_id','model_revision','model_sha256','archive_sha256')}
        self.reference['preview_sha256']=self.preview_sha256
        self.epoch=str(uuid.uuid5(uuid.NAMESPACE_URL,digest(self.reference)))
        self.sessions={};self.validations={}

    def current(self):
        if digest(json.loads(self.preview_path.read_text()))!=self.preview_sha256:raise ValueError('Room reference changed. Restart the editor.')

    def start(self, observation):
        self.current()
        if observation['camera_id']!=self.camera_id:raise ValueError('Wrong camera source')
        if observation.get('source_authenticated') is not True:raise ValueError('Authenticated camera required')
        image=observation['image']
        if image['width']<32 or image['height']<32:raise ValueError('Invalid image size')
        self.sessions={k:v for k,v in self.sessions.items() if self.clock()-v['created']<900}
        self.validations.clear()
        sid=str(uuid.uuid4())
        session={'session_id':sid,'reference':self.reference,'camera_id':self.camera_id,
                 'frame_id':observation['frame_id'],'source_sha256':observation['source_sha256'],
                 'source_received_at':observation['source_received_at'],
                 'capture_freshness':observation.get('capture_freshness','unknown'),
                 'source_stable_id':observation.get('source_stable_id'),
                 'image':image,'created':self.clock()}
        self.sessions[sid]=session
        if len(self.sessions)>4:self.sessions.pop(next(iter(self.sessions)))
        return {k:v for k,v in session.items() if k!='created'}

    def session(self,sid):
        self.current();s=self.sessions.get(sid)
        if not s or self.clock()-s['created']>900:raise ValueError('Snapshot expired. Freeze a new frame and select the points again.')
        return s

    def restore_draft(self,draft):
        """Resume an explicitly supplied private draft after a local restart.

        The frozen frame retains its original receive time; this renews editing
        time only and never establishes fresh sensor evidence or motion rights.
        """
        self.current()
        if draft.get('schema')!='wendy.site-point-draft.v1':raise ValueError('Invalid draft format')
        session=draft['session']
        if session['reference']!=self.reference or session['camera_id']!=self.camera_id:raise ValueError('Draft identity mismatch')
        raw=base64.b64decode(session['image']['data_url'].split(',',1)[1],validate=True)
        if hashlib.sha256(raw).hexdigest()!=session['source_sha256']:raise ValueError('Draft image hash mismatch')
        for row in draft['pairs']:self.floor_point(row)
        self.sessions[session['session_id']]={**session,'created':self.clock(),'editing_resumed':True}

    def refit(self,data):
        if set(data)!={'session_id','pairs'}:raise ValueError('Unexpected refit fields')
        s=self.session(data['session_id']);pairs=data['pairs']
        if not isinstance(pairs,list) or not 6<=len(pairs)<=32:raise ValueError('Provide 6–32 complete pairs')
        for row in pairs:self.floor_point(row)
        pixels=np.asarray([p['pixel'] for p in pairs],dtype=float)
        world=np.asarray([p['map_xyz_m'][:2] for p in pairs],dtype=float)
        comparison=compare_models(pixels,world,[s['image']['width'],s['image']['height']])
        model=comparison['selected_model'];predictions=image_points(model,world)
        return {'preview':True,'passed':False,'validation_id':None,'limit_m':.15,
                'max_error_m':model['max_error_m'],'comparison':comparison,
                'point_errors':[{'index':i,'kind':p['kind'],'error_m':model['error_m'][i],
                                 'predicted_pixel':predictions[i].tolist()} for i,p in enumerate(pairs)],
                'interpretation':'Geometric fit in map metres. Radial lens models require better held-out prediction; all input points are preserved.'}

    def floor_point(self,row):
        if set(row)!={'pixel','map_xyz_m','surface_id','kind'}:raise ValueError('Unexpected point fields')
        p=np.asarray(row['map_xyz_m'],dtype=float)
        if p.shape!=(3,) or not np.isfinite(p).all():raise ValueError('Invalid map point')
        mesh=next((m for m in self.preview['meshes'] if m['id']==row['surface_id']),None)
        if mesh is None or mesh['category']!='Floor':raise ValueError('Choose a point on the Room 3 floor, not a wall or raised object.')
        vertices=np.asarray(mesh['vertices'],dtype=float)
        top=float(vertices[:,2].max())
        if abs(p[2]-top)>.025:raise ValueError('Choose the top floor surface.')
        for indices in mesh['triangles']:
            triangle=vertices[indices]
            if np.max(np.abs(triangle[:,2]-top))>.025:continue
            xy=triangle[:,:2];a=(xy[1:]-xy[0]).T
            if abs(np.linalg.det(a))<1e-10:continue
            uv=np.linalg.solve(a,p[:2]-xy[0])
            if min(uv)>=-1e-5 and sum(uv)<=1+1e-5:return p[:2].tolist()
        raise ValueError('Point is outside the captured floor.')

    def validate(self,data):
        if set(data)!={'session_id','pairs'}:raise ValueError('Unexpected validation fields')
        s=self.session(data['session_id']);pairs=data['pairs']
        if not isinstance(pairs,list) or len(pairs)>32:raise ValueError('Too many points')
        fit=[];check=[]
        for row in pairs:
            if row.get('kind') not in ('fit','check'):raise ValueError('Choose Fit or Check for each pair')
            point={'pixel':row['pixel'],'map_xy_m':self.floor_point(row)}
            (fit if row['kind']=='fit' else check).append(point)
        if len(fit)<6 or len(check)<2:raise ValueError('Add at least 6 fit pairs and 2 independent check pairs.')
        value={'version':1,'camera_id':self.camera_id,'map_epoch':self.epoch,
               'image_size':[s['image']['width'],s['image']['height']],
               'fit_points':fit,'check_points':check,'source_uncertainty_m':0}
        # Compute errors even for a failed fit so the operator can repair the
        # worst pairs. Only a fit under the retained limit receives a save token.
        calibration=FloorCalibration(value,max_error_m=float('inf'))
        fit_pixels=np.asarray([p['pixel'] for p in fit],dtype=float)
        fit_world=np.asarray([p['map_xy_m'] for p in fit],dtype=float)
        comparison=compare_models(fit_pixels,fit_world,value['image_size'])
        model=comparison['selected_model']
        errors=[]
        for i,row in enumerate(pairs):
            expected=np.asarray(row['map_xyz_m'][:2],dtype=float)
            predicted=map_points(model,np.asarray([row['pixel']],dtype=float))[0]
            # Also show where the known floor point should appear in the image.
            back=image_points(model,np.asarray([expected]))[0]
            errors.append({'index':i,'kind':row['kind'],'error_m':float(np.linalg.norm(predicted-expected)),
                           'predicted_xy_m':predicted.tolist(),'predicted_pixel':back.tolist()})
        max_error=max(p['error_m'] for p in errors)
        passed=max_error<=.15
        token=str(uuid.uuid4()) if passed else None
        saved={'schema':'wendy.site-floor-calibration.v2','reference':self.reference,
               'camera_id':self.camera_id,'source_stable_id':s['source_stable_id'],
               'frame_id':s['frame_id'],'source_sha256':s['source_sha256'],
               'source_received_at':s['source_received_at'],'capture_freshness':s['capture_freshness'],
               'image_size':value['image_size'],'pairs':pairs,'floor_calibration':value,
               'projection_model':model,'coverage_pixels':calibration.coverage,
               'max_error_m':max_error,'point_errors':errors,'lens_model_comparison':comparison,
               'map_metric_accuracy':'not independently measured',
               'method':'operator-paired floor landmarks; independent check points',
               'navigation_ready':False,'saved_at_unix':None}
        if passed:self.validations[token]={'session_id':s['session_id'],'pairs_hash':digest(pairs),'value':saved}
        return {'validation_id':token,'passed':passed,'max_error_m':max_error,'comparison':comparison,
                'limit_m':.15,'point_errors':errors,'coverage_pixels':calibration.coverage,
                'interpretation':'Camera to Room 3 floor only. Robot registration and physical map accuracy are separate.'}

    def save(self,data):
        if set(data)!={'session_id','validation_id','pairs'}:raise ValueError('Unexpected save fields')
        self.session(data['session_id']);v=self.validations.get(data['validation_id'])
        if not v or v['session_id']!=data['session_id'] or v['pairs_hash']!=digest(data['pairs']):
            raise ValueError('Points changed or validation expired. Validate again before saving.')
        value={**v['value'],'saved_at_unix':time.time()}
        self.directory.mkdir(parents=True,exist_ok=True)
        name=f"{self.reference['site_id']}-{self.camera_id}.json"
        target=self.directory/name
        fd,tmp=tempfile.mkstemp(dir=self.directory,prefix='.alignment-')
        try:
            with os.fdopen(fd,'w') as file:json.dump(value,file,indent=2,allow_nan=False)
            os.replace(tmp,target)
        finally:
            if os.path.exists(tmp):os.unlink(tmp)
        return {'saved':True,'saved_file':name,'max_error_m':value['max_error_m'],
                'reference':self.reference,'navigation_ready':False,
                'message':'Camera-to-Room-3 floor alignment saved. Go2 registration remains separate.'}

    def saved(self):
        path=self.directory/f"{self.reference['site_id']}-{self.camera_id}.json"
        if not path.exists():return None
        value=json.loads(path.read_text())
        if value.get('reference')!=self.reference:raise ValueError('Saved alignment belongs to a different map')
        return value
