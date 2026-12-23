#!/usr/bin/env python3
"""Validate a Wendy desktop scan and prepare read-only geometry for the debug UI.

Use an isolated environment with usd-core==26.11. No service restart, map
activation, robot pose assignment, camera alignment or network request occurs.
"""
import argparse
from collections import Counter
import json
import math
from pathlib import Path
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
from site_archive import SiteArchive

def build_preview(archive,model_path):
    from pxr import Usd,UsdGeom,Gf
    stage=Usd.Stage.Open(str(model_path))
    if not stage:raise ValueError('USD_stage_unavailable')
    if str(UsdGeom.GetStageUpAxis(stage))!='Y':raise ValueError('expected_Y_up_site_model')
    units=float(UsdGeom.GetStageMetersPerUnit(stage))
    if not math.isclose(units,archive.site['metresPerModelUnit'],rel_tol=1e-6):raise ValueError('model_metric_scale_mismatch')
    cache=UsdGeom.XformCache();meshes=[]
    for prim in stage.Traverse():
        if not prim.IsA(UsdGeom.Mesh):continue
        mesh=UsdGeom.Mesh(prim);points=mesh.GetPointsAttr().Get();counts=mesh.GetFaceVertexCountsAttr().Get();indices=mesh.GetFaceVertexIndicesAttr().Get()
        if not points or len(points)>100000 or not counts or sum(counts)!=len(indices):raise ValueError('unsupported_mesh_topology')
        transform=cache.GetLocalToWorldTransform(prim);vertices=[]
        for point in points:
            p=transform.Transform(Gf.Vec3d(*point));v=[float(p[0])*units,-float(p[2])*units,float(p[1])*units]
            if not all(math.isfinite(x) and abs(x)<1000 for x in v):raise ValueError('invalid_mesh_position')
            vertices.append(v)
        triangles=[];offset=0
        for count in counts:
            face=list(indices[offset:offset+count]);offset+=count
            if count!=3 or any(i<0 or i>=len(vertices) for i in face):raise ValueError('expected_triangulated_mesh_face')
            for i in range(1,count-1):triangles.append([face[0],face[i],face[i+1]])
        # Multiple references compose onto one group. The group's strongest
        # category can be Wall even for a Door sibling; read its authored spec.
        specs=prim.GetPrimStack()
        category=next((str(spec.nameParent.customData['Category']) for spec in specs if spec.nameParent and 'Category' in spec.nameParent.customData),'Unknown')
        meshes.append({'id':str(prim.GetPath()),'name':prim.GetName(),'category':category,'vertices':vertices,'triangles':triangles})
    if not meshes or len(meshes)>512:raise ValueError('invalid_mesh_count')
    all_points=[p for mesh in meshes for p in mesh['vertices']]
    return {'schema':'wendy.site-preview.v1',**archive.summary(),'source_file':model_path.name,
            'display_coordinates':'x=site X, y=-site Z, z=site Y; metres; display basis only, not Go2 registration',
            'bounds':[[min(p[i] for p in all_points) for i in range(3)],[max(p[i] for p in all_points) for i in range(3)]],
            'categories':dict(Counter(m['category'] for m in meshes)),'meshes':meshes}

def main():
    p=argparse.ArgumentParser(description=__doc__);p.add_argument('archives',type=Path,nargs='+');p.add_argument('--output',type=Path,required=True);a=p.parse_args()
    reports=[]
    for path in a.archives:
        archive=SiteArchive.read(path)
        with tempfile.TemporaryDirectory() as temporary:
            model=Path(temporary)/'model.usdz';model.write_bytes(archive.model)
            preview=build_preview(archive,model);preview['source_file']=path.name
        destination=a.output/archive.site['id'].lower();destination.mkdir(parents=True,exist_ok=True)
        # Validation and composition complete before any durable output is written.
        (destination/'model.usdz').write_bytes(archive.model)
        (destination/'visual-map.json').write_text(json.dumps(archive.reference,separators=(',',':')))
        (destination/'site.json').write_text(json.dumps(archive.site,indent=2)+'\n')
        (destination/'preview.json').write_text(json.dumps(preview,separators=(',',':'))+'\n')
        reports.append({**archive.summary(),'source_file':path.name,'categories':preview['categories'],'bounds':preview['bounds'],'preview':str(destination/'preview.json')})
    print(json.dumps(reports,indent=2))
if __name__=='__main__':main()
