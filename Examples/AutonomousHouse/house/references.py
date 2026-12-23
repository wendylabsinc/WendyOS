"""Durable on-device Gaussian reference banks and geometric learned matching."""
import ctypes
import base64
import json
import math
import os
from pathlib import Path
import platform
import resource
import threading
import time
import uuid
from concurrent.futures import ThreadPoolExecutor
import numpy as np
from PIL import Image
from site_archive import SiteArchive
from .gaussians import GaussianRenderer,camera_pose,unproject
from .landmarks import Solution,REASONS,camera_lens,digest,save
from .neural import NeuralMatcher,WEIGHTS
from .site import SiteScene
from .reference_sampling import reference_samples, sample_pose, validation_pose
from .reference_retrieval import RetrievalIndex, representatives

class ReferenceBank:
    def __init__(self,source,directory):
        self.source=Path(source);self.directory=Path(directory);self.directory.mkdir(parents=True,exist_ok=True)
        self.lock=threading.Lock();self.worker=None;self.engine=None;self.views=[];self.manifest=None;self.preview=None;self.retrieval=None
        self.state=dict(state='idle',message='Build reference views from the scan’s Gaussian appearance on this device.')
        self.lib=ctypes.CDLL('/opt/libhouse-localization.so')
        array=np.ctypeslib.ndpointer(dtype=np.float64,flags='C_CONTIGUOUS')
        for name in ('WSSolveCamera','HouseSolveWithNominalLens','WSSolveCameraEstimated'):
            solver=getattr(self.lib,name);solver.restype=Solution
            solver.argtypes=[array,array,ctypes.c_int,ctypes.c_int,ctypes.c_int]+([] if name.endswith('Estimated') else [array])
        for path in self.directory.glob('*/status.json'):
            try:
                state=json.loads(path.read_text())
                if state.get('state')=='running':save(path,dict(state,state='interrupted',message='App restarted during reference building.'))
            except (ValueError,TypeError,AttributeError):
                save(path,dict(state='failed',message='Reference job status was unreadable after restart.'))
        try:
            active=json.loads((self.directory/'active.json').read_text());folder=self.directory/uuid.UUID(active['id']).hex
            if digest(folder/'manifest.json')!=active['sha256']:raise ValueError('Reference manifest checksum mismatch')
            manifest=json.loads((folder/'manifest.json').read_text());manifest['bank_sha256']=active['sha256']
            if manifest['archive_sha256']!=digest(self.source/'source.wendysite'):raise ValueError('Reference scan changed')
            self.load(folder,manifest)
            self.state=dict(state='ready',id=folder.name,message='Gaussian references loaded.',report=manifest['report'])
        except FileNotFoundError:pass
        except (ValueError,KeyError,TypeError) as error:self.state=dict(state='failed',message=str(error))

    def snapshot(self):return dict(self.state, preview=self.preview)

    def load(self,folder,manifest):
        views=[]
        for item in manifest['views']:
            name=f"view-{int(item['index']):03d}.npz";path=folder/name
            if digest(path)!=item['sha256']:raise ValueError('Reference feature checksum mismatch')
            with np.load(path,allow_pickle=False) as data:views.append({k:data[k] for k in data.files})
        self.views,self.manifest=views,manifest
        self.preview="data:image/jpeg;base64,"+base64.b64encode((folder/"view-000.jpg").read_bytes()).decode()

    def submit(self):
        if os.environ.get('HOUSE_ON_DEVICE')!='1' or platform.system()!='Linux':raise ValueError('Reference building must run on the device')
        if not self.lock.acquire(blocking=False):raise ValueError('Reference service is busy; try again shortly')
        try:
            if self.worker and self.worker.is_alive():raise ValueError('Reference build already running')
            job=uuid.uuid4().hex;folder=self.directory/job;folder.mkdir()
            self.state=dict(state='running',id=job,progress=0,message='Loading learned vision models on this device.')
            save(folder/'status.json',self.state)
            self.worker=threading.Thread(target=self.build,args=(folder,),daemon=True,name='gaussian-reference-builder');self.worker.start()
        finally:self.lock.release()
        return self.snapshot()

    def build(self,folder):
        previous=(self.views,self.manifest)
        with self.lock:
            try:
                start=time.monotonic();self.engine=self.engine or NeuralMatcher()
                scene=SiteScene.load(self.source);scan=SiteArchive.read(self.source/'source.wendysite');renderer=GaussianRenderer(scan)
                samples,sampling=reference_samples(scene)
                save(folder/'sampling.json',dict(recipe=sampling,samples=samples))
                f=512/(2*math.tan(math.radians(85)/2));lens=np.array([f,f,256,192],dtype=float)
                views=[];items=[]
                with ThreadPoolExecutor(max_workers=2,thread_name_prefix='gaussian-render') as pool:
                    pending={}
                    for i,sample in enumerate(samples):
                        # Two native renders at a time; never queue the whole image bank.
                        for j in range(i,min(i+2,len(samples))):
                            if j not in pending:
                                pending[j]=pool.submit(renderer.render,sample_pose(samples[j],scene),lens)
                        pose=sample_pose(sample,scene)
                        rgb,depth,alpha=pending.pop(i).result()
                        valid_fraction=float((depth>0).mean())
                        if valid_fraction>=.15:
                            features=self.engine.extract(rgb)
                            valid,xyz=unproject(features['keypoints'],depth,lens,pose)
                            if len(valid)>=32:
                                points3d=np.full((len(features['keypoints']),3),np.nan,dtype=np.float64);points3d[valid]=xyz
                                view=dict(features,xyz=points3d,transform=pose,lens=lens)
                                view['retrieval']=representatives(view)
                                index=len(views);path=folder/f'view-{index:03d}.npz'
                                np.savez_compressed(path,**view);Image.fromarray(rgb).save(folder/f'view-{index:03d}.jpg',quality=90)
                                np.savez_compressed(folder/f'depth-{index:03d}.npz',depth=depth,opacity=alpha)
                                if index==0:self.preview="data:image/jpeg;base64,"+base64.b64encode((folder/"view-000.jpg").read_bytes()).decode()
                                views.append(view);items.append(dict(index=index,sha256=digest(path),valid_depth_fraction=valid_fraction,
                                                                    keypoints=len(valid),sample=sample))
                        self.state=dict(state='running',id=folder.name,progress=(i+1)/len(samples)*.8,
                                        rendered_views=i+1,planned_views=len(samples),
                                        message=f'Rendered {i+1}/{len(samples)} views, including wall mounts. Kept {len(views)} with usable depth.')
                        save(folder/'status.json',self.state)
                if len(views)<8:raise ValueError('Too few Gaussian views with reliable depth and image detail')
                self.views=views
                provisional=dict(archive_sha256=scan.archive_sha256,frame=scan.summary()['coordinate_frame'],floor=scene.floor)
                self.manifest=provisional
                validation=[]
                wall_indices=[i for i,item in enumerate(items) if item['sample']['kind']=='wall']
                interior_indices=[i for i,item in enumerate(items) if item['sample']['kind']=='interior']
                test_indices=[]
                groups={}
                for i in wall_indices:groups.setdefault(items[i]['sample']['wall_id'],[]).append(i)
                for round_index in range(24):
                    for group in groups.values():
                        if len(test_indices)<24 and round_index<len(group):
                            index=group[round_index*len(group)//min(24,len(group))]
                            if index not in test_indices:test_indices.append(index)
                if interior_indices:
                    test_indices.extend(interior_indices[i] for i in np.linspace(0,len(interior_indices)-1,min(6,len(interior_indices)),dtype=int))
                self.retrieval=None
                for index in test_indices:
                    sample=items[index]['sample'];pose=validation_pose(sample,scene)
                    if pose is None:continue
                    # Shifted novel viewpoints, never copied reference images.
                    rgb,_,_=renderer.render(pose,lens)
                    profile=dict(width=512,height=384,measured_calibration=True,intrinsics=lens.tolist(),distortion=[0]*5)
                    result=self.infer_unlocked(rgb,profile)
                    correct=False;distance=None;angle=None
                    if result.get('world_from_camera'):
                        fitted=np.array(result['world_from_camera']);distance=float(np.linalg.norm(fitted[:3,3]-pose[:3,3]))
                        angle=math.degrees(math.acos(float(np.clip((np.trace(fitted[:3,:3].T@pose[:3,:3])-1)/2,-1,1))))
                        correct=distance<=.3 and angle<=10
                    validation.append(dict(kind=sample['kind'],wall_id=sample.get('wall_id'),accepted=result['status']=='estimated',correct=correct,position_error_m=distance,
                                           rotation_error_deg=angle,matches=result['matches'],inliers=result['inliers']))
                accepted=sum(v['accepted'] for v in validation);correct=sum(v['accepted'] and v['correct'] for v in validation)
                wall_accepted=sum(v['kind']=='wall' and v['accepted'] for v in validation)
                passed=accepted>=2 and correct==accepted and (not sampling['wall_samples'] or wall_accepted>=6)
                report=dict(rendered_validation=validation,accepted=accepted,correct=correct,passed=passed,
                            live_accuracy_measured=False,views=len(views),gaussian_splats=len(renderer.splats),
                            wall_views=len(wall_indices),interior_views=len(interior_indices),wall_accepted=wall_accepted,
                            validation_views=len(validation),sampling=sampling,
                            device=self.engine.device,elapsed_seconds=time.monotonic()-start,max_rss_kb=resource.getrusage(resource.RUSAGE_SELF).ru_maxrss)
                manifest=dict(provisional,schema='wendy.gaussian-references.v2',views=items,weights=WEIGHTS,
                              lightglue_revision='5a650c444718caffc2669dc0094cde908f42dd73',report=report)
                save(folder/'manifest.json',manifest)
                if not passed:raise ValueError(f'Rendered validation rejected activation: {correct}/{accepted} accepted poses correct out of {len(validation)} tests; {wall_accepted} wall poses accepted')
                save(self.directory/'active.json',dict(id=folder.name,sha256=digest(folder/'manifest.json')))
                manifest['bank_sha256']=digest(folder/'manifest.json')
                self.manifest=manifest
                self.state=dict(state='ready',id=folder.name,message='Gaussian reference bank ready. Live pose accuracy remains unmeasured.',report=report)
            except Exception as error:
                self.views,self.manifest=previous;self.retrieval=None
                self.state=dict(state='failed',id=folder.name,message=str(error))
            save(folder/'status.json',self.state)

    def infer(self,rgb,profile):
        if not self.views or not self.lock.acquire(blocking=False):return None
        try:
            self.engine=self.engine or NeuralMatcher()
            return self.infer_unlocked(rgb,profile)
        finally:self.lock.release()

    def infer_unlocked(self,rgb,profile):
        start=time.monotonic();query=self.engine.extract(rgb);h,w=rgb.shape[:2]
        result=dict(origin='live',method='aliked_lightglue_gaussian_pnp',status='uncertain',pose=None,candidate_pose=None,
                    confidence=0.,frame=self.manifest['frame'],keypoints=len(query['keypoints']),matches=0,inliers=0,
                    raw_matches=0,depth_matches=0,
                    reason='No Gaussian reference passed geometric checks.',latency_ms=0.,device=self.engine.device,
                    calibration_verified=False,model_sha256=self.manifest.get('bank_sha256',self.manifest['archive_sha256']))
        if len(query['keypoints'])<12:
            result.update(reason='Too little image detail for learned matching.',latency_ms=(time.monotonic()-start)*1000)
            return result
        if self.retrieval is None or self.retrieval.views is not self.views:
            self.retrieval=RetrievalIndex(self.views,self.engine)
        ranked=self.retrieval.rank(query)
        best=None;accepted=[];candidates=[]
        lens,measured=camera_lens(profile,w,h)
        minimum=12 if measured else 8
        result.update(calibration_verified=measured,lens_source='measured_checkerboard' if measured else 'nominal_or_estimated')
        if lens is not None and not measured:result['nominal_horizontal_fov_deg']=profile.get('nominal_horizontal_fov_deg')
        for index in ranked[:4]:
            view=self.views[index];pairs,scores=self.engine.match(query,view)
            raw_matches=len(pairs)
            valid=np.isfinite(view['xyz'][pairs[:,1]]).all(axis=1)
            pairs,scores=pairs[valid],scores[valid]
            item=dict(reference=int(index),raw_matches=raw_matches,depth_matches=len(pairs),
                      matches=0,inliers=0,solver_reason=1,reprojection_rms_px=None)
            # Dedupe physical landmarks and query pixels before robust pose fitting.
            pixels=[];points=[]
            for j in np.argsort(-scores):
                a,b=pairs[j];p=view['xyz'][b];uv=query['keypoints'][a]
                if any(np.linalg.norm(p-v)<.025 for v in points) or any(np.linalg.norm(uv-v)<2 for v in pixels):continue
                pixels.append(uv);points.append(p)
            if len(points)<minimum:
                candidates.append(dict(item,matches=len(points)))
                continue
            args=(np.ascontiguousarray(points,dtype=np.float64),np.ascontiguousarray(pixels,dtype=np.float64),len(points),w,h)
            solved=(self.lib.WSSolveCamera if measured else self.lib.HouseSolveWithNominalLens)(*args,lens) if lens is not None else self.lib.WSSolveCameraEstimated(*args)
            item.update(matches=len(points),inliers=solved.inliers,solver_reason=solved.reason,
                        reprojection_rms_px=solved.rms if math.isfinite(solved.rms) and solved.rms>0 else None)
            candidates.append(item)
            if best is None or solved.inliers>best['inliers']:best=item
            if solved.success:accepted.append((solved,item))
        if candidates:best=max(candidates,key=lambda item:(item['inliers'],item['matches'],item['raw_matches']))
        if best:result.update(best)
        result['candidates']=candidates
        if accepted:
            solved,item=max(accepted,key=lambda pair:pair[0].inliers);t=np.array(solved.world_from_camera).reshape(4,4,order='F')
            # Distinct accepted hypotheses must agree before presenting a pose.
            others=[np.array(s.world_from_camera).reshape(4,4,order='F') for s,_ in accepted]
            agree=all(np.linalg.norm(t[:3,3]-o[:3,3])<.4 and np.trace(t[:3,:3].T@o[:3,:3])>1+2*math.cos(math.radians(15)) for o in others)
            if agree:
                pos,forward=t[:3,3],t[:3,2];pose=[float(pos[0]),float(-pos[2]),math.atan2(-forward[2],forward[0])]
                result.update(item,status='estimated',pose=pose,world_from_camera=t.tolist(),height_m=float(pos[1]-self.manifest['floor']),
                              reason='Geometric pose from Gaussian references and learned image matches.',calibration_verified=measured,
                              lens_source='measured_checkerboard' if measured else 'nominal_or_estimated',confidence=solved.inliers/max(1,item['matches']))
            else:result['reason']='Multiple reference views give conflicting poses.'
        elif best:
            result['reason']=REASONS.get(best['solver_reason'],'Geometry not verified.')
            if best['raw_matches']>=minimum and best['depth_matches']<minimum:
                result['reason']=f"Matched {best['raw_matches']} image features, but only {best['depth_matches']} have reliable scan depth."
        result['latency_ms']=(time.monotonic()-start)*1000
        return result
