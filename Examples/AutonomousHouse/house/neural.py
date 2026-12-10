"""Pinned ALIKED/LightGlue. Native-resolution tiles bound extractor memory."""
import hashlib
import os
from pathlib import Path
import urllib.request
import numpy as np
import cv2

WEIGHTS={
 'aliked-n16.pth':'5be8704840ed662d9d8c561bf7279c222092674e7eb05fd0feab94899e9d82f2',
 'aliked_lightglue_v0-1_arxiv.pth':'d975e965b105311a6143194852297dff4f02aea5cc2e10cecfed966ca0e22503'}

class NeuralMatcher:
    def __init__(self):
        import torch
        from lightglue import ALIKED,LightGlue
        self.torch=torch
        torch.set_num_threads(2)
        os.environ['TORCH_HOME']='/data/torch'
        cache=Path('/data/torch/hub/checkpoints');cache.mkdir(parents=True,exist_ok=True)
        urls=['https://github.com/Shiaoming/ALIKED/raw/main/models/aliked-n16.pth',
              'https://github.com/cvg/LightGlue/releases/download/v0.1_arxiv/aliked_lightglue.pth']
        for (name,expected),url in zip(WEIGHTS.items(),urls):
            path=cache/name
            if not path.exists():
                temporary=path.with_suffix('.download')
                with urllib.request.urlopen(url,timeout=60) as response,temporary.open('wb') as output:
                    total=0
                    while chunk:=response.read(1024*1024):
                        total+=len(chunk)
                        if total>60_000_000:raise ValueError('Vision weight download too large')
                        output.write(chunk)
                if hashlib.sha256(temporary.read_bytes()).hexdigest()!=expected:raise ValueError('Vision weight checksum mismatch')
                temporary.replace(path)
            if hashlib.sha256(path.read_bytes()).hexdigest()!=expected:
                raise ValueError('Pretrained vision weight checksum mismatch: '+name)
        self.device='cuda' if torch.cuda.is_available() else 'cpu'
        self.extractor=ALIKED(max_num_keypoints=512).eval().to(self.device)
        self.matcher=LightGlue(features='aliked',flash=False).eval().to(self.device)

    def extract(self,rgb,pyramid=True):
        torch=self.torch;h,w=rgb.shape[:2];keys=[];descriptors=[];scores=[]
        if rgb.std()<1:
            return dict(keypoints=np.empty((0,2),np.float32),descriptors=np.empty((0,128),np.float32),image_size=np.array([w,h],np.float32),scores=np.empty(0,np.float32))
        # Every sensor pixel is processed. Overlap retains context at tile edges.
        side=640;overlap=96
        xs=list(range(0,max(1,w-side+1),side-overlap));ys=list(range(0,max(1,h-side+1),side-overlap))
        if xs[-1]+side<w:xs.append(max(0,w-side))
        if ys[-1]+side<h:ys.append(max(0,h-side))
        with torch.inference_mode():
            for y in ys:
                for x in xs:
                    tile=torch.from_numpy(np.ascontiguousarray(rgb[y:y+side,x:x+side])).permute(2,0,1).to(self.device).float()/255.
                    result=self.extractor.extract(tile,resize=None)
                    keys.append(result['keypoints'][0].cpu().numpy()+[x,y]);descriptors.append(result['descriptors'][0].cpu().numpy())
                    scores.append(result['keypoint_scores'][0].cpu().numpy())
        keys=np.concatenate(keys);descriptors=np.concatenate(descriptors);scores=np.concatenate(scores)
        chosen=[];seen=set()
        for i in np.argsort(-scores):
            cell=tuple(np.rint(keys[i]/4).astype(int))
            if cell in seen:continue
            seen.add(cell);chosen.append(i)
            if len(chosen)>=768:break
        result=dict(keypoints=keys[chosen].astype(np.float32),descriptors=descriptors[chosen],
                    image_size=np.array([w,h],dtype=np.float32),scores=scores[chosen])
        if pyramid and max(w,h)>1024:
            scale=512/max(w,h);nw,nh=round(w*scale),round(h*scale)
            coarse=self.extract(cv2.resize(rgb,(nw,nh),interpolation=cv2.INTER_AREA),pyramid=False)
            coarse['keypoints']=((coarse['keypoints']+.5)*[w/nw,h/nh]-.5).astype(np.float32)
            for k in ('keypoints','descriptors','scores'):result[k]=np.concatenate((result[k],coarse[k]))
        return result

    def match(self,query,reference):
        torch=self.torch
        def tensor(f):return {k:torch.from_numpy(np.ascontiguousarray(f[k]))[None].to(self.device) for k in ('keypoints','descriptors','image_size')}
        with torch.inference_mode():
            result=self.matcher(dict(image0=tensor(query),image1=tensor(reference)))
        return result['matches'][0].cpu().numpy(),result['scores'][0].cpu().numpy()
