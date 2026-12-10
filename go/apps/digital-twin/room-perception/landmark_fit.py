"""Geometric floor fitting with bounded, cross-validated radial distortion.

Coordinates are never edited or dropped. Lens centre and normalization are
fixed to the image centre / long edge; estimated coefficients are not measured
intrinsics. An unsupported distortion model is explicitly rejected.
"""
import numpy as np
import cv2
from scipy.optimize import least_squares
from floor_calibration import normalize, project


def legacy_fit(pixels,world,size):
    a,ta=normalize(np.asarray(pixels));b,tb=normalize(np.asarray(world));rows=[];rhs=[]
    for (x,y),(u,v) in zip(a,b):rows.extend([[x,y,1,0,0,0,-u*x,-u*y],[0,0,0,x,y,1,-v*x,-v*y]]);rhs.extend([u,v])
    h=np.r_[np.linalg.lstsq(rows,rhs,rcond=None)[0],1].reshape(3,3)
    return {'matrix':(np.linalg.inv(tb)@h@ta).tolist(),'distortion':[],'image_size':list(size),'degree':0}

def camera(size):
    w,h=size;s=float(max(size));return np.array([[s,0,w/2],[0,s,h/2],[0,0,1.]])

def undistort(pixels,k,size):
    pixels=np.asarray(pixels,dtype=float)
    if not len(k):return pixels.copy()
    K=camera(size)
    return cv2.undistortPointsIter(pixels.reshape(-1,1,2),K,np.r_[k,np.zeros(5-len(k))],None,K,
        (cv2.TERM_CRITERIA_COUNT|cv2.TERM_CRITERIA_EPS,40,1e-12)).reshape(-1,2)

def distort(pixels,k,size):
    pixels=np.asarray(pixels,dtype=float);center=np.asarray(size)/2;scale=max(size)
    n=(pixels-center)/scale;r2=np.sum(n*n,axis=1)
    factor=1+(k[0]*r2 if len(k) else 0)+(k[1]*r2*r2 if len(k)>1 else 0)
    return center+n*np.asarray(factor).reshape(-1,1)*scale if len(k) else pixels.copy()

def map_points(model,pixels):
    return project(np.asarray(model['matrix']),undistort(pixels,model['distortion'],model['image_size']))

def image_points(model,world):
    return distort(project(np.linalg.inv(np.asarray(model['matrix'])),world),model['distortion'],model['image_size'])

def monotonic(k):
    r2=np.linspace(0,.5,101)
    radial=1+(k[0]*r2 if len(k) else 0)+(k[1]*r2*r2 if len(k)>1 else 0)
    slope=1+(3*k[0]*r2 if len(k) else 0)+(5*k[1]*r2*r2 if len(k)>1 else 0)
    return bool(np.min(radial)>.3 and np.min(slope)>.2)

def fit_model(pixels,world,size,degree=0):
    pixels=np.asarray(pixels,dtype=float);world=np.asarray(world,dtype=float)
    if pixels.shape!=world.shape or pixels.ndim!=2 or pixels.shape[1]!=2 or len(pixels)<6 or not np.isfinite(pixels).all() or not np.isfinite(world).all():raise ValueError('Six finite point pairs are required')
    if degree not in (0,1,2):raise ValueError('Invalid radial model')
    if np.linalg.svd(pixels-pixels.mean(0),compute_uv=False)[-1]<1:raise ValueError('Image landmarks are degenerate')
    if np.linalg.svd(world-world.mean(0),compute_uv=False)[-1]<.01:raise ValueError('Map landmarks are degenerate')
    center=np.asarray(size)/2;scale=float(max(size));target_center=world.mean(0);target_scale=max(np.mean(np.linalg.norm(world-target_center,axis=1)),.1)
    initial_h,_=cv2.findHomography((pixels-center)/scale,(world-target_center)/target_scale,0)
    if initial_h is None or abs(initial_h[2,2])<1e-10:raise ValueError('Degenerate initial homography')
    initial=initial_h.flatten()[:8]/initial_h[2,2]
    def predicted(p):
        q=(undistort(pixels,p[8:],size)-center)/scale
        return project(np.r_[p[:8],1].reshape(3,3),q)*target_scale+target_center
    def residual(p):
        try:return np.nan_to_num((predicted(p)-world).ravel(),nan=1e5,posinf=1e5,neginf=-1e5)
        except (ValueError,cv2.error):return np.full(world.size,1e5)
    best=None
    for k0 in ([0.] if degree==0 else [-.6,-.3,0.,.3,.6]):
        x=np.r_[initial,([k0]+[0.]*(degree-1) if degree else [])]
        fit=least_squares(residual,x,bounds=([-np.inf]*8+[-.8]*degree,[np.inf]*8+[.8]*degree),max_nfev=800,ftol=1e-10,xtol=1e-10,gtol=1e-10)
        if not fit.success or not monotonic(fit.x[8:]):continue
        cost=float(np.sum(residual(fit.x)**2))
        if best is None or cost<best[0]:best=(cost,fit.x)
    if best is None:raise ValueError('No stable monotonic lens solution')
    p=best[1];tn=np.array([[1/scale,0,-center[0]/scale],[0,1/scale,-center[1]/scale],[0,0,1]])
    tw=np.array([[target_scale,0,target_center[0]],[0,target_scale,target_center[1]],[0,0,1]])
    h=tw@np.r_[p[:8],1].reshape(3,3)@tn
    if abs(np.linalg.det(h))<1e-12:raise ValueError('Singular floor fit')
    return {'matrix':h.tolist(),'distortion':p[8:].tolist(),'image_size':list(size),'degree':degree,
            'at_parameter_bound':bool(degree and np.max(np.abs(p[8:]))>.799)}

def compare_models(pixels,world,size,degrees=(0,1,2)):
    pixels=np.asarray(pixels,dtype=float);world=np.asarray(world,dtype=float);reports=[]
    legacy=legacy_fit(pixels,world,size);old_error=np.linalg.norm(map_points(legacy,pixels)-world,axis=1)
    for degree in degrees:
        try:model=fit_model(pixels,world,size,degree)
        except ValueError as e:
            reports.append({'degree':degree,'eligible':False,'reason':str(e)});continue
        errors=np.linalg.norm(map_points(model,pixels)-world,axis=1);loo=[]
        for i in range(len(pixels)):
            mask=np.arange(len(pixels))!=i
            try:
                if mask.sum()<6:raise ValueError('Not enough held-out data')
                held=fit_model(pixels[mask],world[mask],size,degree)
                if held['at_parameter_bound']:raise ValueError('Held-out fit reached lens bound')
                error=float(np.linalg.norm(map_points(held,pixels[[i]])[0]-world[i]))
                loo.append(error if np.isfinite(error) else None)
            except ValueError:loo.append(None)
        report={**model,'error_m':errors.tolist(),'rms_m':float(np.sqrt(np.mean(errors**2))),
                'max_error_m':float(errors.max()),'loo_error_m':loo,'loo_rms_m':float(np.sqrt(np.mean(np.array(loo)**2))) if all(e is not None for e in loo) else None,
                'eligible':not model['at_parameter_bound'] and all(e is not None for e in loo)}
        if model['at_parameter_bound']:report['reason']='Lens coefficient reached its bound; not identified by these landmarks'
        elif len(pixels)<=6:report['reason']='Too few fit pairs for leave-one-out; separate check points are required'
        elif not report['eligible']:report['reason']='Model was not stable across held-out refits'
        reports.append(report)
    baseline=next((r for r in reports if r['degree']==0 and 'matrix' in r),None)
    if baseline is None:raise ValueError('The geometric homography could not be fitted')
    selected=baseline
    for r in reports:
        # Extra lens terms need a meaningful out-of-sample gain, not a tiny
        # numerical reduction on the same points used to fit them.
        if r['degree'] and r.get('eligible') and selected.get('loo_rms_m') is not None and r['loo_rms_m']<max(0,selected['loo_rms_m']*.9-.005):selected=r
    return {'selected_model':selected,'candidates':reports,'distortion_supported':selected['degree']>0,'lens_measured':False,
            'legacy_max_error_m':float(old_error.max()),'legacy_rms_m':float(np.sqrt(np.mean(old_error**2))),
            'selection':'Leave-one-out prediction with monotonicity and parameter-bound checks',
            'points_unchanged':True}
