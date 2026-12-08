"""Estimated floor and conservative height evidence from the accumulated 3D map.
Wall-like is geometric, not semantic; tall furniture may look wall-like.
No height class clears navigation occupancy or the local controller veto.
"""
import math
import os
import numpy as np

FLOOR_BIN_M=.03
CELL_M=.20

def threshold(name,default,minimum,maximum):
    value=float(os.environ.get(name,default))
    if not math.isfinite(value) or not minimum<=value<=maximum:raise ValueError('Invalid '+name)
    return value

LOW_MAX_M=threshold('ROOM_HEIGHT_LOW_MAX_M','.6',.2,1.)
WALL_MIN_M=threshold('ROOM_HEIGHT_WALL_MIN_M','1.2',1.,2.5)

def classify_cloud(data):
    if data.get('schema')!='wendy.go2-cloud.v1' or data.get('units')!='metres' or data.get('coordinate_frame')!='map':raise ValueError('Invalid 3D cloud contract')
    points=np.asarray(data.get('points',[]),dtype=np.float64)
    if points.ndim!=2 or points.shape[1]<3 or not 20<=len(points)<=40000 or not np.isfinite(points[:,:3]).all():raise ValueError('Invalid point cloud')
    xyz=points[:,:3];pose=data['pose'];dist=np.hypot(xyz[:,0]-pose['x'],xyz[:,1]-pose['y'])
    below=xyz[(dist>.5)&(dist<7)&(xyz[:,2]<-.12)&(xyz[:,2]>-2)]
    floor=None
    if data.get('slam_health',{}).get('imu_online') is True and len(below)>100:
        bins=np.floor(below[:,2]/FLOOR_BIN_M).astype(int);candidates=[]
        for b in np.unique(bins):
            z=(b+.5)*FLOOR_BIN_M;inliers=below[np.abs(below[:,2]-z)<=.035]
            if len(inliers)<80:continue
            tiles=np.floor(inliers[:,:2]/.25).astype(int);coverage=len(np.unique(tiles,axis=0))*.25**2
            span=np.ptp(inliers[:,:2],axis=0)
            if coverage<1.5 or min(span)<1:continue
            candidates.append((coverage,len(inliers),inliers))
        if candidates:
            coverage,count,inliers=max(candidates,key=lambda x:(x[0],x[1]))
            z=float(np.median(inliers[:,2])); plane=np.array([0.,0.,z])
            for _ in range(3):
                fit=below[np.abs(below[:,2]-(np.c_[below[:,:2],np.ones(len(below))]@plane))<=.04]
                plane=np.linalg.lstsq(np.c_[fit[:,:2],np.ones(len(fit))],fit[:,2],rcond=None)[0]
            if np.linalg.norm(plane[:2])>math.tan(math.radians(5)):raise ValueError('Floor estimate is too tilted')
            residual=fit[:,2]-(np.c_[fit[:,:2],np.ones(len(fit))]@plane);rms=float(np.sqrt(np.mean(residual**2)))
            z=float(np.array([pose['x'],pose['y'],1])@plane)
            floor={'z_m':round(z,3),'status':'estimated-horizontal-floor','inliers':len(fit),'plane_z_ax_by_c':plane.round(6).tolist(),'coverage_m2':round(coverage,2),'rms_m':round(rms,3),'method':'gravity-aligned horizontal support; not a surveyed floor or full camera calibration'}
    classes=np.zeros(len(xyz),dtype=np.uint8) # 0 unknown/uncertain
    columns=[]
    if floor:
        height=xyz[:,2]-(np.c_[xyz[:,:2],np.ones(len(xyz))]@np.asarray(floor['plane_z_ax_by_c']));classes[np.abs(height)<=.07]=1
        occupied=np.flatnonzero((height>.07)&(height<3.5));groups={}
        for i in occupied:
            key=tuple(np.floor(xyz[i,:2]/CELL_M).astype(int));groups.setdefault(key,[]).append(int(i))
        provisional={}
        for key,ids in groups.items():
            h=height[ids];lo,hi=float(h.min()),float(h.max());vertical_bins=len(np.unique(np.floor(h/.15)))
            tall=len(ids)>=5 and hi>=WALL_MIN_M and hi-lo>=.9 and vertical_bins>=5
            provisional[key]=(ids,lo,hi,tall)
        for key,(ids,lo,hi,tall) in provisional.items():
            adjacent=sum(provisional.get((key[0]+dx,key[1]+dy),(None,None,None,False))[3] for dx,dy in [(1,0),(-1,0),(0,1),(0,-1)])
            category=3 if tall and adjacent else 2 if len(ids)>=3 and hi<=LOW_MAX_M else 4 if len(ids)>=3 else 0
            classes[ids]=category
            if category:columns.append({'xy_m':[round((key[0]+.5)*CELL_M,2),round((key[1]+.5)*CELL_M,2)],'height_min_m':round(lo,2),'height_max_m':round(hi,2),'class_id':category,'points':len(ids)})
    counts={name:int(np.sum(classes==i)) for i,name in enumerate(['uncertain','floor','low_obstacle','wall_like_structure','other_obstacle'])}
    return {**data,'points':points[:,:3].round(3).tolist(),'class_ids':classes.tolist(),'floor':floor,'height_summary':{'point_counts':counts,'columns_count':len(columns),'low_obstacles':[c for c in columns if c['class_id']==2][:80],'wall_like_columns':sum(c['class_id']==3 for c in columns),'classification':'Geometric height evidence only. Tall furniture can be wall-like. Sparse/missing floor items are not clear space.','collision_policy':'All existing obstacles remain blocked; no height class grants movement authority.'},'source_preview_age_s':None}
