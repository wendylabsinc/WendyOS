"""Cheap color attention proposals; never an apple classifier or depth estimate."""
from collections import deque
import numpy as np

def green_regions(image):
    rgb=np.asarray(image,dtype=np.int16)
    r,g,b=rgb[:,:,0],rgb[:,:,1],rgb[:,:,2]
    mask=(g>70)&(g-r>12)&(g-b>18)&(g>r*1.08)&(g>b*1.1)
    h,w=mask.shape;seen=np.zeros(mask.shape,dtype=bool);regions=[]
    for sy,sx in np.argwhere(mask):
        if seen[sy,sx]:continue
        seen[sy,sx]=True;queue=deque([(int(sx),int(sy))]);pixels=[]
        while queue:
            x,y=queue.popleft();pixels.append((x,y))
            for dx,dy in ((1,0),(-1,0),(0,1),(0,-1)):
                nx,ny=x+dx,y+dy
                if 0<=nx<w and 0<=ny<h and mask[ny,nx] and not seen[ny,nx]:
                    seen[ny,nx]=True;queue.append((nx,ny))
        if not 6<=len(pixels)<=6000:continue
        xs,ys=zip(*pixels);x1,x2=min(xs),max(xs)+1;y1,y2=min(ys),max(ys)+1
        width,height=x2-x1,y2-y1
        if width<3 or height<3 or width>w*.25 or height>h*.25 or not .4<=width/height<=2.5:continue
        fill=len(pixels)/(width*height)
        if fill<.25:continue
        # Rank color salience/compactness, not semantic probability.
        strength=float(np.mean([g[y,x]-max(r[y,x],b[y,x]) for x,y in pixels]))
        regions.append((strength*fill,{'label':'green color region','confidence':None,'xyxy':[float(x1),float(y1),float(x2),float(y2)],'proposal_source':'color-attention; not a classifier'}))
    return [row for _,row in sorted(regions,key=lambda x:-x[0])[:6]]
