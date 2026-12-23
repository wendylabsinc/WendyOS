"""Render exported scan appearance and metric depth, entirely on the edge device."""
import ctypes
import math
import numpy as np

class GaussianRenderer:
    def __init__(self, scan, library='/opt/libhouse-localization.so'):
        dtype=np.dtype([('xyz','<f4',(3,)),('normal','<i2',(3,)),('sigma','<u2'),('rgb','u1',(3,)),('pad','u1')])
        records=np.frombuffer(scan.gaussians,dtype=dtype)
        if not len(records):raise ValueError('This scan has no Gaussian appearance data')
        self.splats=np.ascontiguousarray(np.column_stack((records['xyz'],records['normal']/32767.,records['sigma']/10000.,records['rgb']/255.)),dtype=np.float64)
        self.render_native=ctypes.CDLL(library).HouseRenderGaussians
        array=np.ctypeslib.ndpointer(dtype=np.float64,flags='C_CONTIGUOUS')
        self.render_native.argtypes=[array,ctypes.c_int,array,array,ctypes.c_int,ctypes.c_int,
            np.ctypeslib.ndpointer(dtype=np.uint8,flags='C_CONTIGUOUS'),
            np.ctypeslib.ndpointer(dtype=np.float32,flags='C_CONTIGUOUS'),
            np.ctypeslib.ndpointer(dtype=np.float32,flags='C_CONTIGUOUS')]
        self.render_native.restype=ctypes.c_int

    def render(self, transform, lens, width=512, height=384):
        rgb=np.empty((height,width,3),dtype=np.uint8)
        depth=np.zeros((height,width),dtype=np.float32);opacity=np.zeros_like(depth)
        n=self.render_native(self.splats,len(self.splats),np.ascontiguousarray(transform,dtype=np.float64),
                            np.ascontiguousarray(lens,dtype=np.float64),width,height,rgb,depth,opacity)
        if n<0:raise ValueError('Gaussian rendering failed')
        return rgb,depth,opacity

def camera_pose(x,y,height,yaw,pitch,floor):
    # House coordinates are X,-Z; the archive uses Y up.
    forward=np.array([math.cos(pitch)*math.cos(yaw),math.sin(pitch),-math.cos(pitch)*math.sin(yaw)])
    right=np.cross(forward,[0,1,0]);right/=np.linalg.norm(right)
    down=np.cross(forward,right)
    transform=np.eye(4);transform[:3,:3]=np.column_stack((right,down,forward))
    transform[:3,3]=[x,height+floor,-y]
    return transform

def unproject(keys,depth,lens,transform):
    """Reject holes and depth discontinuities before assigning metric landmarks."""
    h,w=depth.shape;pixels=np.rint(keys).astype(int);valid=[];points=[]
    for i,(x,y) in enumerate(pixels):
        if not 2<=x<w-2 or not 2<=y<h-2:continue
        patch=depth[y-1:y+2,x-1:x+2];z=float(depth[y,x])
        if patch.min()<=0 or np.ptp(patch)>.05+.01*z:continue
        p=np.array([(keys[i,0]-lens[2])*z/lens[0],(keys[i,1]-lens[3])*z/lens[1],z])
        points.append(transform[:3,:3]@p+transform[:3,3]);valid.append(i)
    return np.array(valid,dtype=int),np.asarray(points,dtype=np.float64).reshape(-1,3)
