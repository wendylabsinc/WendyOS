"""Pure map routing from Sam's atomic grid; no actuator endpoint exists here."""
import base64
import hashlib
import heapq
import io
import math
import time
import uuid
import numpy as np
from PIL import Image, ImageDraw

class NavigationRefused(ValueError): pass

def wrap(angle): return math.atan2(math.sin(angle),math.cos(angle))

ESCAPE_CLEARANCE_M = .35
BODY_CLEARANCE_M = .25
MAX_ESCAPE_M = 2.0
# Going through a doorway (site routes only). Go2 lines up DOOR_PRE_M before the measured centre of the opening,
# on its axis, then walks straight through on the controller's forward_doorway step. Within DOOR_ZONE_M of the door
# line nothing else is offered: the controller refuses turns and sidesteps that close to the jambs anyway.
DOOR_PRE_M = .9
DOOR_LINEUP_LATERAL_M = .3
DOOR_ZONE_M = .65
DOOR_ENGAGE_M = 2.5          # route distance to the door line at which lining up takes over
DOOR_BODY_HALF_M = .27       # half Go2's width plus what the controller's flank check needs
DOOR_MAX_SKEW_DEG = 15
DOORWAY_FLANK_MIN_M = .22    # Go2 controller's deployed flank floor, measured from the LiDAR
FLANK_TIGHT_M = .26          # recenter while there is still clearance to move
FLANK_ROOM_M = .55           # room on the other side for a 0.25 m sidestep
DOOR_AHEAD_M = .68           # the controller wants the strip ahead clear to 0.6 m for a doorway step; a little more here
DOOR_SHIFT_FLANK_M = .36     # a 0.1 m sidestep needs that flank clear by the controller's 0.22 m plus the step
BACKUP_STEP_M = .25
PATH_RANGE_GATE_M = .8       # the controller's deployed forward and rear corridor limit
# Floor that must be clear beyond the end of a longer forward step, metres.
OVERSHOOT_M = .25
BODY_AXES = (('backward', math.pi, 0), ('left', math.pi / 2, 1), ('right', -math.pi / 2, 1), ('forward', 0.0, 2))


def flank_ranges(explorer):
    keys = ('min_left_dist_m', 'min_right_dist_m')
    if not all(key in explorer for key in keys):
        return None
    values = tuple(explorer[key] for key in keys)
    if any(v is not None and (type(v) not in (int, float) or not math.isfinite(v) or v < 0) for v in values):
        return None
    return tuple(math.inf if v is None else v for v in values)


def _inflate(source, clearance, res):
    n, m = source.shape
    blocked = source.copy()
    radius = math.ceil(clearance / res)
    for dx in range(-radius, radius + 1):
        for dy in range(-radius, radius + 1):
            if math.hypot(dx, dy) * res > clearance + 1e-9:
                continue
            ax, bx = max(0, dx), min(n, n + dx)
            ay, by = max(0, dy), min(m, m + dy)
            blocked[ax:bx, ay:by] |= source[ax - dx:bx - dx, ay - dy:by - dy]
    return blocked


def astar_grid_route(start, goal, free, step_weight=None):
    """Find an eight-connected route without cutting blocked corners."""
    queue = [(0, 0, start)]
    cost, parent = {start: 0}, {}
    visits = 0
    while queue:
        _, g, current = heapq.heappop(queue)
        if g != cost[current]:
            continue
        if current == goal:
            cells = [goal]
            while cells[-1] != start:
                cells.append(parent[cells[-1]])
            return cells[::-1]
        visits += 1
        if visits > 30000:
            break
        for dx, dy in ((1, 0), (-1, 0), (0, 1), (0, -1), (1, 1), (1, -1), (-1, 1), (-1, -1)):
            nxt = (current[0] + dx, current[1] + dy)
            if not free(nxt):
                continue
            if dx and dy and (not free((nxt[0], current[1])) or not free((current[0], nxt[1]))):
                continue
            weight = step_weight(nxt) if step_weight else 1.0
            new_cost = g + math.hypot(dx, dy) * weight
            if new_cost < cost.get(nxt, float('inf')):
                cost[nxt], parent[nxt] = new_cost, current
                heapq.heappush(queue, (new_cost + math.dist(nxt, goal), new_cost, nxt))
    raise NavigationRefused('no_known_free_route')


class MapGrid:
    def __init__(self,data,clearance=.55,require_idle_owner=True,escape_clearance=ESCAPE_CLEARANCE_M):
        if data.get('schema')!='wendy.go2-map.v1': raise NavigationRefused('map_contract_missing')
        try: uuid.UUID(data['map_epoch'])
        except (ValueError,KeyError,TypeError): raise NavigationRefused('map_epoch_invalid')
        age=data.get('age_s'); health=data.get('slam_health',{})
        if not isinstance(age,(float,int)) or not math.isfinite(age) or not 0<=age<=.5: raise NavigationRefused('map_stale')
        if health.get('confidence',0)<.65 or health.get('consecutive_rejects',1)!=0: raise NavigationRefused('localization_unhealthy')
        owner=data.get('explorer') or {}
        self.explorer=owner
        # Only a read-only route preview may skip this; every motion path keeps the default.
        if require_idle_owner and (owner.get('running') is not False or owner.get('dry_run') is not True or owner.get('state') not in ('idle','stopped') or owner.get('goal') is not None or owner.get('path')!=[]):
            raise NavigationRefused('competing_mapper_owner')
        grid=data['grid']; n,m=grid['width'],grid['height']
        if grid.get('encoding')!='base64-uint8-x-major' or n!=320 or m!=320 or grid.get('resolution_m')!=.1 or grid.get('origin_xy_m')!=[-16.,-16.]: raise NavigationRefused('map_geometry_changed')
        raw=base64.b64decode(grid['data'],validate=True)
        if len(raw)!=n*m or hashlib.sha256(raw).hexdigest()!=grid['sha256']:raise NavigationRefused('grid_integrity_failed')
        self.cells=np.frombuffer(raw,dtype=np.uint8).reshape((n,m));self.res=.1;self.origin=(-16.,-16.);self.epoch=data['map_epoch'];self.scan_id=data['scan_id'];self.age_s=age;self.source_timestamp=data.get('source_timestamp_unix')
        if np.any(self.cells>2):raise NavigationRefused('grid_values_invalid')
        self.pose=data['pose']
        if not all(isinstance(self.pose.get(k),(int,float)) and math.isfinite(self.pose[k]) for k in ['x','y','yaw_rad']):raise NavigationRefused('pose_invalid')
        source=self.cells!=1
        site_meta=data.get('site_route') or {}
        site_escape=site_meta.get('live_escape_clearance_m')
        if isinstance(site_escape,(int,float)) and math.isfinite(site_escape) and .15<=site_escape<escape_clearance:
            escape_clearance=float(site_escape)
        body_clearance=min(BODY_CLEARANCE_M,escape_clearance)
        # Hard local live-LiDAR safety grid: BOTH occupied (2) and unseen (0) cells block physical motion.
        self.blocked=_inflate(source,clearance,self.res)
        self.tight_blocked=_inflate(source,min(clearance,escape_clearance),self.res) if clearance>escape_clearance else self.blocked.copy()
        self.env_tight_blocked=self.tight_blocked.copy()
        self.body_blocked=_inflate(source,min(clearance,body_clearance),self.res) if clearance>body_clearance else self.blocked.copy()
        # Optional two-layer cross-room global planning grid (only when enabled by SiteRouter):
        # prefers >= 0.55 m open clearance (1.0x), allows 0.35 m studio aisles (2.5x cost) and
        # 0.25 m passable doorway throats (3.0x cost), and routes across unseen Room 3 floor (1.5x),
        # while every physical step still strictly gates on live LiDAR seen & clear cells (cells == 1).
        self.allow_unseen_global=bool(site_meta.get('allow_unseen_global'))
        self.doorway_mask=np.zeros((n,m),dtype=bool)
        self.door_crossings=[]
        if self.allow_unseen_global:
            passable_doors=site_meta.get('passable_doors') or []
            if passable_doors:
                dimg=Image.new('L',(n,m))
                ddraw=ImageDraw.Draw(dimg)
                for seg in passable_doors:
                    if isinstance(seg,list) and len(seg)==2:
                        pts=[((p[0]-self.origin[0])/self.res,(p[1]-self.origin[1])/self.res) for p in seg]
                        ddraw.line(pts,fill=255,width=19)
                self.doorway_mask=np.asarray(dimg).T>0
            global_source=self.cells==2
            self.global_open_blocked=_inflate(global_source,clearance,self.res)
            g_aisle=_inflate(global_source,min(clearance,ESCAPE_CLEARANCE_M),self.res)
            g_door=_inflate(global_source,min(clearance,BODY_CLEARANCE_M),self.res)
            self.global_blocked=np.where(self.doorway_mask,g_door,g_aisle) if np.any(self.doorway_mask) else g_aisle
            # Each measured opening gets a lane along its axis for planning: LiDAR found that gap, and the scan's
            # jambs (placed with the wall-fit error) must not close it. Motion through it is checked separately.
            limg=Image.new('L',(n,m));ldraw=ImageDraw.Draw(limg)
            for door in site_meta.get('door_crossings') or []:
                try:
                    c=[float(v) for v in door['centre_xy_m']];nrm=[float(v) for v in door['normal']];width=float(door['width_m'])
                except (KeyError,TypeError,ValueError):continue
                if len(c)!=2 or len(nrm)!=2 or not all(map(math.isfinite,[*c,*nrm,width])) or abs(math.hypot(*nrm)-1)>.01 or not .5<=width<=3:continue
                axis_c,axis_n=door.get('door_centre_xy_m') or c,door.get('door_normal') or nrm
                self.door_crossings.append({'id':door.get('id'),'name':door.get('name'),'centre':c,'normal':nrm,'width':width,'provisional':door.get('provisional') is True,
                                            'axis_centre':[float(v) for v in axis_c],'axis_normal':[float(v) for v in axis_n]})
                reach=DOOR_PRE_M+.2
                ldraw.line([((c[0]+k*reach*nrm[0]-self.origin[0])/self.res,(c[1]+k*reach*nrm[1]-self.origin[1])/self.res) for k in (-1,1)],fill=255,width=5)
            if self.door_crossings:
                self.global_blocked=self.global_blocked&~((np.asarray(limg).T>0)&(self.cells!=2))
        else:
            self.global_open_blocked=self.blocked
            self.global_blocked=self.blocked
        self.start=self.cell(self.pose['x'],self.pose['y'])
        self.needs_escape=False
        # Between the jambs of a measured opening Go2 never has ordinary clearance. It may stand there: door_step moves it on.
        self.in_door_zone=self.cells[self.start]==1 and any(abs(s)<DOOR_ZONE_M+.3 and abs(v)<=door['width']/2+.05
                                                           for door in self.door_crossings if not door['provisional'] for s,v in [self.door_frame(door,[self.pose['x'],self.pose['y']])])
        if not self.live_step_free(self.start) and not self.in_door_zone and self.allow_unseen_global and self.cells[self.start]==1:
            # Go2 stands on floor LiDAR has cleared but nearer to something than routes keep. The controller now judges
            # every move on what is in its way, so within half a metre of where it stands the planner uses body-width
            # clearance and walks it out, instead of refusing to plan at all.
            sx,sy=self.start;reach=math.ceil(.5/self.res)
            xs,ys=np.ogrid[:n,:m];near=(xs-sx)**2+(ys-sy)**2<=reach**2
            for layer in ('blocked','tight_blocked','env_tight_blocked','global_blocked','global_open_blocked'):
                setattr(self,layer,np.where(near,self.body_blocked,getattr(self,layer)))
        if not self.live_step_free(self.start) and not self.in_door_zone:
            if clearance>escape_clearance and self.tight_free(self.start) and self._escape_candidates():
                self.needs_escape=True
            else:
                raise NavigationRefused('start_clearance_not_mapped')

    @staticmethod
    def door_frame(door,xy):
        """A point relative to an opening: distance through it (along its normal) and across it."""
        dx,dy=xy[0]-door['centre'][0],xy[1]-door['centre'][1];nx,ny=door['normal']
        return dx*nx+dy*ny,-dx*ny+dy*nx
    def cell(self,x,y):return (math.floor((x-self.origin[0])/self.res),math.floor((y-self.origin[1])/self.res))
    def point(self,c):return [self.origin[0]+(c[0]+.5)*self.res,self.origin[1]+(c[1]+.5)*self.res]
    def free(self,c):return 0<=c[0]<320 and 0<=c[1]<320 and not self.blocked[c]
    def tight_free(self,c):return 0<=c[0]<320 and 0<=c[1]<320 and not self.tight_blocked[c]
    def env_tight_free(self,c):return 0<=c[0]<320 and 0<=c[1]<320 and not self.env_tight_blocked[c]
    def body_free(self,c):return 0<=c[0]<320 and 0<=c[1]<320 and not self.body_blocked[c]
    def global_free(self,c):return 0<=c[0]<320 and 0<=c[1]<320 and not self.global_blocked[c]
    def live_step_free(self,c):
        """Live LiDAR clear for actual motion: strictly requires cells==1 (seen & clear) with
        0.55 m in strict mode, or 0.35 m aisle / 0.25 m passable doorway throat in cross-room mode."""
        if not (0<=c[0]<320 and 0<=c[1]<320): return False
        if not self.blocked[c]: return True
        if not self.allow_unseen_global: return False
        if not self.tight_blocked[c]: return True
        return bool(self.doorway_mask[c]) and not self.body_blocked[c]
    def _line_on(self,a,b,check):
        steps=max(1,math.ceil(math.dist(a,b)/(self.res/3)))
        return all(check(self.cell(a[0]+(b[0]-a[0])*i/steps,a[1]+(b[1]-a[1])*i/steps)) for i in range(steps+1))
    def line(self,a,b):return self._line_on(a,b,self.free)
    def live_step_line(self,a,b):return self._line_on(a,b,self.live_step_free)
    def tight_line(self,a,b):return self._line_on(a,b,self.tight_free)
    def env_tight_line(self,a,b):return self._line_on(a,b,self.env_tight_free)
    def body_line(self,a,b):return self._line_on(a,b,self.body_free)

    def _escape_candidates(self):
        """Short body-aligned rays (preferred) and BFS exits from a tight start to full clearance."""
        out=[]
        seen_exits=set()
        x,y,yaw=self.pose['x'],self.pose['y'],self.pose['yaw_rad']
        # 1. Prefer straight translation along body axes (backward first) so Go2 backs out without spinning.
        for _,rel,prio in BODY_AXES:
            theta=yaw+rel
            dx,dy=math.cos(theta),math.sin(theta)
            cells=[self.start]
            steps=int(round(MAX_ESCAPE_M/.05))
            for i in range(1,steps+1):
                dist=i*.05
                c=self.cell(x+dist*dx,y+dist*dy)
                if not self.body_free(c):
                    break
                if c!=cells[-1]:
                    px,py=cells[-1]
                    if abs(c[0]-px)==1 and abs(c[1]-py)==1 and (not self.body_free((c[0],py)) or not self.body_free((px,c[1]))):
                        break
                    cells.append(c)
                if self.free(c):
                    if c not in seen_exits:
                        seen_exits.add(c)
                        out.append((0,round(dist,2),prio,cells))
                    break
        # 2. Fallback: shortest 8-connected escape in tight_free (up to MAX_ESCAPE_M) for L-shaped tight spots.
        max_g=MAX_ESCAPE_M/self.res
        queue=[(0.0,self.start)];cost={self.start:0.0};parent={}
        while queue:
            g,cur=heapq.heappop(queue)
            if g!=cost[cur]:continue
            if self.free(cur):
                if cur not in seen_exits:
                    seen_exits.add(cur)
                    path=[cur]
                    while path[-1]!=self.start:path.append(parent[path[-1]])
                    out.append((1,round(g*self.res,2),3,list(reversed(path))))
                if len(out)>=8:break
                continue
            for dx,dy in [(1,0),(-1,0),(0,1),(0,-1),(1,1),(1,-1),(-1,1),(-1,-1)]:
                nxt=(cur[0]+dx,cur[1]+dy)
                if not self.tight_free(nxt):continue
                if dx and dy and (not self.tight_free((cur[0]+dx,cur[1])) or not self.tight_free((cur[0],cur[1]+dy))):continue
                ng=g+math.hypot(dx,dy)
                if ng<=max_g+1e-9 and ng<cost.get(nxt,float('inf')):
                    cost[nxt]=ng;parent[nxt]=cur;heapq.heappush(queue,(ng,nxt))
        out.sort(key=lambda item:(item[0],item[1],item[2]))
        return [item[3] for item in out]

    def _astar(self,start,goal):
        # Go2's wide-floor, unseen-floor, and measured-doorway preferences
        # belong to its grid, while the search is shared with G1.
        def weight(cell):
            unseen = 1.5 if self.cells[cell] == 0 else 1.0
            narrow = 1.0 if not self.global_open_blocked[cell] else (3.0 if self.doorway_mask[cell] else 2.5)
            return unseen * narrow
        return astar_grid_route(start, goal, self.global_free, weight if self.allow_unseen_global else None)

    def route(self,goal):
        if not self.global_free(goal):raise NavigationRefused('goal_not_traversable')
        if not self.needs_escape:
            return self._astar(self.start,goal)
        for escape in self._escape_candidates():
            try:
                tail=self._astar(escape[-1],goal)
                return escape+tail[1:]
            except NavigationRefused:
                continue
        raise NavigationRefused('no_known_free_route')

    def candidates(self):
        out=[];x,y=self.pose['x'],self.pose['y']
        for angle in range(0,360,45):
            theta=self.pose['yaw_rad']+math.radians(angle)
            for radius in [1.25,1.,.75]:
                cell=self.cell(x+radius*math.cos(theta),y+radius*math.sin(theta))
                try:route=self.route(cell)
                except NavigationRefused:continue
                points=[self.point(c) for c in route]
                if len(route)*self.res>2.5:continue
                out.append({'id':'v'+str(angle//45),'xy_m':self.point(cell),'path_m':points,'purpose':'new local viewpoint; room membership not inferred from map'})
                break
        return out

    def image(self,options):
        x,y=self.start;half=32;lo=(max(0,x-half),max(0,y-half));hi=(min(320,x+half),min(320,y+half))
        palette=np.array([[50,56,66],[225,229,233],[195,65,65]],dtype=np.uint8)
        # World +X to image right, +Y up; explicit legend avoids image/body confusion.
        img=Image.fromarray(np.flipud(palette[self.cells[lo[0]:hi[0],lo[1]:hi[1]]].transpose(1,0,2))).resize((512,512),Image.Resampling.NEAREST)
        draw=ImageDraw.Draw(img)
        def px(point):return ((point[0]-self.origin[0]-lo[0]*self.res)/((hi[0]-lo[0])*self.res)*512,512-(point[1]-self.origin[1]-lo[1]*self.res)/((hi[1]-lo[1])*self.res)*512)
        pose=[self.pose['x'],self.pose['y']];p=px(pose)
        for option in options:
            q=px(option['xy_m']);draw.line([px(a) for a in option['path_m']],fill='#40a4b8',width=2);draw.ellipse((q[0]-5,q[1]-5,q[0]+5,q[1]+5),fill='#005e84');draw.text((q[0]+6,q[1]),option['id'],fill='#101010')
        draw.ellipse((p[0]-6,p[1]-6,p[0]+6,p[1]+6),fill='#d9a400')
        q=px([pose[0]+.5*math.cos(self.pose['yaw_rad']),pose[1]+.5*math.sin(self.pose['yaw_rad'])]);draw.line((p,q),fill='#af7900',width=4)
        draw.rectangle((0,0,512,34),fill='#10151b');draw.text((5,3),'Sam LiDAR map | +X right / +Y up | red=occupied, dark=unknown',fill='white');draw.text((5,18),'Gold=Hesai heading (body alignment candidate) | options=v0..v7',fill='white')
        buf=io.BytesIO();img.save(buf,'JPEG',quality=88);raw=buf.getvalue()
        return {'mime':'image/jpeg','data_url':'data:image/jpeg;base64,'+base64.b64encode(raw).decode(),'sha256':hashlib.sha256(raw).hexdigest()}

class Navigator:
    def __init__(self,read,rooms,clearance=.55,radius=2.,clock=time.monotonic,heading_tolerance_deg=20,max_forward_m=1.,turn_and_go=False):
        # Longest single forward step offered, metres (0.25 increments; up to 1.0 m standard, up to 2.5 m with turn_and_go).
        # Longer steps are only offered on a straight, clear stretch of the route; doorways stay on door_step.
        self.turn_and_go=bool(turn_and_go)
        max_limit=2.5 if self.turn_and_go else 1.
        if not math.isfinite(max_forward_m) or not .25<=max_forward_m<=max_limit:raise ValueError("Invalid maximum forward step")
        self.max_forward=math.floor(max_forward_m/.25+1e-9)*.25
        self.read,self.rooms,self.clearance,self.clock=read,rooms,clearance,clock
        if not math.isfinite(heading_tolerance_deg) or not 15<=heading_tolerance_deg<=25:raise ValueError("Invalid heading tolerance")
        self.heading_tolerance_rad=math.radians(heading_tolerance_deg)
        self.radius=radius
        self.plans={};self.offers={};self.current_epoch=None;self.origin_room=None
    def map(self):
        grid=MapGrid(self.read(),self.clearance)
        if grid.epoch!=self.current_epoch:
            self.plans.clear();self.offers.clear();self.origin_room=None;self.current_epoch=grid.epoch
        return grid
    def options(self,room_id=None):
        grid=self.map()
        self.prune_plans()
        self.offers={key:value for key,value in self.offers.items() if self.clock()-value["created"]<=10}
        # The room name is supplied by the operator in configuration, not by a
        # pixel-to-floor projection. Seed only the current room at startup.
        if self.origin_room is None:
            if self.rooms.get('_current_map_epoch')!=grid.epoch or not self.rooms.get('_current_room'):
                raise NavigationRefused('room_map_binding_missing')
            self.origin_room={'room_id':self.rooms['_current_room'],'map_epoch':grid.epoch,'xy_m':[grid.pose['x'],grid.pose['y']]}
        current=self.origin_room['room_id']
        options=grid.candidates() if room_id in (None,current) else []
        previous=[p['goal'] for p in self.plans.values() if p.get('arrived') is True]
        options=[o for o in options if math.dist(o['xy_m'],self.origin_room['xy_m'])<=self.radius and all(math.dist(o['xy_m'],p)>.5 for p in previous)]
        if room_id and room_id!=current:
            anchor=self.rooms.get(room_id,{}).get('map_anchor')
            if anchor and anchor.get('map_epoch')==grid.epoch:
                goal=anchor.get('xy_m');path=grid.route(grid.cell(*goal));options=[{'id':'room-entry','xy_m':goal,'path_m':[grid.point(c) for c in path]}]
        offer_id=str(uuid.uuid4());self.offers[offer_id]={'options':options,'map_epoch':grid.epoch,'pose':dict(grid.pose),'room_id':room_id,'created':self.clock()}
        return {'offer_id':offer_id,'schema':'wendy.go2-navigation.v1','map_epoch':grid.epoch,'scan_id':grid.scan_id,'age_s':grid.age_s,'source_timestamp_unix':grid.source_timestamp,'pose':grid.pose,'current_room':current,'requested_room':room_id,
                'options':options,'image':grid.image(options),'reason':None if options else 'room_anchor_missing_or_no_safe_vantage','read_only':True,'body_heading_qualified':False}
    def plan(self,option_id,epoch,room_id,offer_id):
        grid=self.map();offer=self.offers.get(offer_id)
        if grid.epoch!=epoch:raise NavigationRefused('map_epoch_changed')
        if not offer or offer['map_epoch']!=epoch or offer['room_id']!=room_id or self.clock()-offer['created']>10:raise NavigationRefused('waypoint_offer_expired')
        if math.hypot(grid.pose['x']-offer['pose']['x'],grid.pose['y']-offer['pose']['y'])>.1 or abs(wrap(grid.pose['yaw_rad']-offer['pose']['yaw_rad']))>math.radians(10):raise NavigationRefused('pose_changed_since_offer')
        option=next((x for x in offer['options'] if x['id']==option_id),None)
        if not option:raise NavigationRefused('waypoint_not_offered')
        grid.route(grid.cell(*option['xy_m']))
        pid=str(uuid.uuid4());self.plans[pid]={'id':pid,'map_epoch':epoch,'goal':option['xy_m'],'room_id':room_id,'created':self.clock(),'qualified':False,'before':None}
        # Bound in-memory handles; plans cannot outlive the mission window.
        for old in list(self.plans):
            if self.clock()-self.plans[old]['created']>120:self.plans.pop(old,None)
        return self.progress(pid)
    def object_plan(self, target, grid):
        if target['map_position']['map_epoch'] != grid.epoch:
            raise NavigationRefused('map_epoch_changed')
        if target['room_id'] != self.rooms.get('_current_room') or self.rooms.get('_current_map_epoch') != grid.epoch:
            raise NavigationRefused('object_room_map_binding_missing')
        uncertainty = target['uncertainty_m']
        if not math.isfinite(uncertainty) or not 0 <= uncertainty <= .25:
            raise NavigationRefused('object_location_too_uncertain')
        point = [target['map_position']['x_m'], target['map_position']['y_m']]
        exclusion_m = self.clearance + uncertainty
        self.reserve_target(grid, point, exclusion_m)
        position = [grid.pose['x'], grid.pose['y']]
        stand_off = exclusion_m + .5
        choices = []
        for degrees in range(0, 360, 30):
            angle = math.radians(degrees)
            cell = grid.cell(point[0]+stand_off*math.cos(angle), point[1]+stand_off*math.sin(angle))
            xy = grid.point(cell)
            if math.dist(position, xy) <= self.radius:
                choices.append((math.dist(position, xy), cell))
        for _, cell in sorted(choices):
            try:
                route = grid.route(cell)
            except NavigationRefused:
                continue
            self.prune_plans()
            pid = str(uuid.uuid4())
            self.plans[pid] = {'id': pid, 'map_epoch': grid.epoch, 'goal': grid.point(cell),
                               'room_id': target['room_id'], 'created': self.clock(), 'qualified': False,
                               'target_xy': point, 'target_exclusion_m': exclusion_m,
                               'object_id': target.get('object_id'), 'object_label': target.get('label'),
                               'uncertainty_m': uncertainty}
            return self.route_snapshot(grid, self.plans[pid], [position, *[grid.point(c) for c in route[1:]]])
        raise NavigationRefused('no_safe_object_viewpoint')

    def point_plan(self, goal, grid, max_route_m=3., target=None):
        """A plan to one operator-chosen point on the current map. Same grid, clearance and steps as any other plan.

        target: {object_id, label, xy_m, uncertainty_m, keep_clear_m}. The goal is then a viewpoint: the zone
        round the object stays blocked on every step, and Go2 turns to face it on arrival.
        """
        if target and target.get('keep_clear_m', 0) > 0:
            self.reserve_target(grid, target['xy_m'], target['keep_clear_m'])
        cell = grid.cell(*goal)
        route = grid.route(cell)
        points = [[grid.pose['x'], grid.pose['y']], *[grid.point(c) for c in route[1:]]]
        if sum(math.dist(a, b) for a, b in zip(points, points[1:])) > max_route_m:
            raise NavigationRefused('route_longer_than_limit')
        self.prune_plans()
        pid = str(uuid.uuid4())
        self.plans[pid] = {'id': pid, 'map_epoch': grid.epoch, 'goal': grid.point(cell), 'room_id': None,
                           'created': self.clock(), 'qualified': False, 'clicked_goal': list(goal)}
        if target:
            goal_pt = grid.point(cell)
            self.plans[pid].update(target_xy=list(target['xy_m']), target_exclusion_m=target.get('keep_clear_m', 0),
                                   target_max_dist_m=max(.50, math.dist(goal_pt, target['xy_m']) + .25),
                                   object_id=target['object_id'], object_label=target['label'], uncertainty_m=target['uncertainty_m'])
        return self.route_snapshot(grid, self.plans[pid], points)

    def route_snapshot(self, grid, plan, points):
        points = [[grid.pose['x'],grid.pose['y']], *points[1:]]
        result = {'plan_id':plan['id'], 'map_epoch':grid.epoch, 'scan_id':grid.scan_id,
                  'robot_pose':dict(grid.pose), 'goal_xy_m':list(plan['goal']), 'path_m':points,
                  'read_only':True}
        if 'target_xy' in plan:
            result.update(object_id=plan['object_id'], label=plan['object_label'],
                          object_position={'map_epoch':grid.epoch, 'x_m':plan['target_xy'][0], 'y_m':plan['target_xy'][1]},
                          uncertainty_m=plan['uncertainty_m'])
            plan['route_snapshot'] = result
            plan['route_updated'] = self.clock()
        return result

    @staticmethod
    def reserve_target(grid, point, exclusion_m):
        xs = grid.origin[0] + (np.arange(320) + .5) * grid.res
        ys = grid.origin[1] + (np.arange(320) + .5) * grid.res
        mask = np.hypot(xs[:, None]-point[0], ys[None, :]-point[1]) <= exclusion_m + grid.res
        grid.blocked |= mask
        grid.global_blocked |= mask
        grid.tight_blocked |= mask
        grid.body_blocked |= mask
        if mask[grid.start]:
            raise NavigationRefused('robot_inside_object_standoff')
        if not grid.live_step_free(grid.start) and not grid.in_door_zone and (not grid.needs_escape or not grid.tight_free(grid.start) or not grid._escape_candidates()):
            raise NavigationRefused('start_clearance_not_mapped')

    def prune_plans(self):
        for pid in list(self.plans):
            if self.clock()-self.plans[pid]['created'] > 120:
                del self.plans[pid]
        while len(self.plans) >= 64:
            del self.plans[next(iter(self.plans))]

    def progress(self,pid):
        grid=self.map();plan=self.plans.get(pid)
        if not plan or plan['map_epoch']!=grid.epoch:raise NavigationRefused('plan_expired_or_map_changed')
        if self.clock()-plan['created']>120:raise NavigationRefused('plan_expired')
        if 'target_xy' in plan and plan.get('target_exclusion_m', 0) > 0: self.reserve_target(grid, plan['target_xy'], plan['target_exclusion_m'])
        p=grid.pose;goal=plan['goal'];position=[p['x'],p['y']]
        distance=math.dist(position,goal)
        if 'target_xy' in plan:
            tx, ty = plan['target_xy']
            target_dist = math.dist(position, [tx, ty])
            if distance <= .25 and target_dist <= plan.get('target_max_dist_m', .50):
                error = wrap(math.atan2(ty-p['y'],tx-p['x'])-p['yaw_rad'])
                if abs(error) > math.radians(15 if self.turn_and_go else 20):
                    deg = round(abs(math.degrees(error)))
                    if self.turn_and_go and deg <= 25:
                        action = {'action':'align_left' if error>0 else 'align_right', 'amount':max(5, deg)}
                    elif self.turn_and_go:
                        action = {'action':'rotate_left' if error>0 else 'rotate_right', 'amount':min(90, max(30, deg))}
                    else:
                        action = {'action':'rotate_left' if error>0 else 'rotate_right', 'amount':min(90,max(30,deg))}
                    return self.step(grid, plan, action, distance, [position])
                plan['arrived']=True
                self.route_snapshot(grid, plan, [position])
                return {'plan_id':pid,'map_epoch':grid.epoch,'arrived':True,'pose':p,'body_heading_qualified':plan['qualified']}
        elif distance<=.35:
            plan['arrived']=True
            self.route_snapshot(grid, plan, [position])
            return {'plan_id':pid,'map_epoch':grid.epoch,'arrived':True,'pose':p,'body_heading_qualified':plan['qualified']}
        if self.can_back_away(grid, plan, position):
            x, y = position
            end = [x - BACKUP_STEP_M * math.cos(p['yaw_rad']), y - BACKUP_STEP_M * math.sin(p['yaw_rad'])]
            return self.step(grid, plan, self.backup_step(plan, position), distance, [position, end])
        route=grid.route(grid.cell(*goal));points=[grid.point(c) for c in route]
        door=self.door_step(grid,position,points)
        if isinstance(door,dict):
            return self.step(grid, plan, door, distance, points)
        if door is not None:
            route=door;points=[grid.point(c) for c in route]      # first to the line-up point in front of the door
        if grid.allow_unseen_global and self.turn_and_go and (distance <= 1.25 or grid.needs_escape):
            direct = self.short_body_step(grid, position, points)
            if direct is not None:
                return self.step(grid, plan, direct, distance, points)
        if grid.needs_escape:
            # Translate straight out of tight starts (doorways/corners) without spinning in place.
            exit_idx=next((i for i,c in enumerate(route) if grid.free(c)),len(route)-1)
            look_idx=min(len(points)-1,max(exit_idx,min(5,len(points)-1)))
            look=points[look_idx]
            escape_heading=math.atan2(look[1]-p['y'],look[0]-p['x'])
            candidates=[]
            for act,rel,prio in BODY_AXES:
                theta=p['yaw_rad']+rel
                end=[p['x']+.50*math.cos(theta),p['y']+.50*math.sin(theta)]
                if not (grid.body_line(position,end) and grid.tight_free(grid.cell(*end))):
                    continue
                ang_err=abs(wrap(escape_heading-theta))
                reaches_free=any(grid.free(grid.cell(p['x']+d*math.cos(theta),p['y']+d*math.sin(theta))) for d in (.25,.35,.50))
                if ang_err<=math.radians(75) or reaches_free:
                    candidates.append((0 if reaches_free and ang_err<=math.radians(90) else 1,ang_err,prio,act))
            candidates.sort()
            if not candidates:
                raise NavigationRefused('swept_escape_corridor_not_clear')
            return self.step(grid, plan, {'action':candidates[0][3],'amount':.25}, distance, points)
        if self.turn_and_go:
            look=self._line_of_sight_target(grid,position,points)
            heading=math.atan2(look[1]-p['y'],look[0]-p['x']);error=wrap(heading-p['yaw_rad'])
            err_deg=round(math.degrees(error))
            if abs(err_deg)<=10:
                walk_len=self._straight_clear_length(grid,position,p['yaw_rad'],points,distance)
                if walk_len>1.:
                    # Hermes carries longer straight legs on the compound command with zero yaw.
                    return self.step(grid, plan, {'action':'turn_and_forward','angle_deg':0,'amount':walk_len}, distance, points)
                if walk_len>=.25:
                    return self.step(grid, plan, {'action':'forward','amount':walk_len}, distance, points)
            else:
                # A fresh step after turning validates the actual heading and live corridor before walking.
                deg=abs(err_deg)
                if deg<30:
                    action={'action':'align_left' if err_deg>0 else 'align_right','amount':min(25,deg)}
                else:
                    action={'action':'rotate_left' if err_deg>0 else 'rotate_right','amount':min(90,deg)}
                return self.step(grid, plan, action, distance, points)
        look=points[min(5,len(points)-1)]
        heading=math.atan2(look[1]-p['y'],look[0]-p['x']);error=wrap(heading-p['yaw_rad'])
        if abs(error)>self.heading_tolerance_rad:
            action={'action':'rotate_left' if error>0 else 'rotate_right','amount':min(90,max(30,round(abs(math.degrees(error)))))}
        else:
            # Require full clearance (0.55 m) across the 0.25 m step (including object keep-clear)
            # and >= 0.35 m environment clearance (env_tight_line) across the 0.50 m overshoot corridor.
            end25=[p['x']+.25*math.cos(p['yaw_rad']),p['y']+.25*math.sin(p['yaw_rad'])]
            end50=[p['x']+.50*math.cos(p['yaw_rad']),p['y']+.50*math.sin(p['yaw_rad'])]
            tail_ok=grid.env_tight_line if 'target_xy' in plan else grid.tight_line
            if grid.live_step_line(position,end50) or (grid.live_step_line(position,end25) and tail_ok(position,end50)):
                action={'action':'forward','amount':self.forward_length(grid,plan,position,points,distance)}
            else:
                # Forward ray grazes an inflated obstacle even though the A* route is clear:
                # first try a lateral sidestep toward the route, then a 30/45 deg turn into clear space.
                action=None
                side_order=('left','right') if error>=0 else ('right','left')
                for side in side_order:
                    ang=p['yaw_rad']+(math.pi/2 if side=='left' else -math.pi/2)
                    lat25=[p['x']+.25*math.cos(ang),p['y']+.25*math.sin(ang)]
                    lat50=[p['x']+.50*math.cos(ang),p['y']+.50*math.sin(ang)]
                    step_pos=[p['x']+.25*math.cos(ang),p['y']+.25*math.sin(ang)]
                    fwd_after=[step_pos[0]+.25*math.cos(p['yaw_rad']),step_pos[1]+.25*math.sin(p['yaw_rad'])]
                    if grid.live_step_line(position,lat25) and grid.tight_line(position,lat50) and grid.live_step_line(step_pos,fwd_after):
                        action={'action':side,'amount':.25}
                        break
                if action is None:
                    turn_order=('rotate_left','rotate_right') if error>=0 else ('rotate_right','rotate_left')
                    for deg in (30,45):
                        for turn in turn_order:
                            ang=p['yaw_rad']+math.radians(deg if turn=='rotate_left' else -deg)
                            t25=[p['x']+.25*math.cos(ang),p['y']+.25*math.sin(ang)]
                            t50=[p['x']+.50*math.cos(ang),p['y']+.50*math.sin(ang)]
                            if grid.live_step_line(position,t25) and grid.tight_line(position,t50):
                                action={'action':turn,'amount':deg}
                                break
                        if action is not None:
                            break
                if action is None:
                    raise NavigationRefused('swept_forward_corridor_not_clear')
        return self.step(grid, plan, action, distance, points)

    @staticmethod
    def can_back_away(grid, plan, position, front_limit=DOOR_AHEAD_M):
        if not grid.allow_unseen_global or plan.get('backed_away'):
            return False
        if 'backup_from' in plan and math.dist(plan['backup_from'], position) >= BACKUP_STEP_M * .6:
            plan['backed_away'] = True
            return False
        front = grid.explorer.get('min_corridor_front_m')
        rear = grid.explorer.get('min_rear_dist_m')
        flanks = flank_ranges(grid.explorer)
        reach = BACKUP_STEP_M + OVERSHOOT_M
        if not (type(front) in (int, float) and 0 < front <= front_limit
                and type(rear) in (int, float) and math.isfinite(rear) and rear > PATH_RANGE_GATE_M + reach
                and flanks is not None and min(flanks) > DOORWAY_FLANK_MIN_M):
            return False
        yaw = grid.pose['yaw_rad']
        end = [position[0] - reach * math.cos(yaw), position[1] - reach * math.sin(yaw)]
        return grid.body_line(position, end)

    @staticmethod
    def backup_step(plan, position):
        plan.setdefault('backup_from', position)
        return {'action': 'backward', 'amount': BACKUP_STEP_M}

    def short_body_step(self, grid, position, points):
        """Use a short sidestep or reverse when it follows the route from the current heading."""
        flanks = flank_ranges(grid.explorer)
        if flanks is None or min(flanks) <= DOORWAY_FLANK_MIN_M:
            return None
        aim = points[min(4, len(points) - 1)]
        heading = math.atan2(aim[1] - position[1], aim[0] - position[0])
        yaw = grid.pose['yaw_rad']
        reach = BACKUP_STEP_M + OVERSHOOT_M
        rear = grid.explorer.get('min_rear_dist_m')
        candidates = (
            ('backward', math.pi, rear, PATH_RANGE_GATE_M),
            ('left', math.pi / 2, flanks[0], DOORWAY_FLANK_MIN_M),
            ('right', -math.pi / 2, flanks[1], DOORWAY_FLANK_MIN_M),
        )
        for action, offset, clearance, gate in candidates:
            angle = yaw + offset
            if abs(wrap(heading - angle)) > math.radians(25) or type(clearance) not in (int, float) or not clearance > gate + reach:
                continue
            end = [position[0] + reach * math.cos(angle), position[1] + reach * math.sin(angle)]
            if grid.body_line(position, end) and not self._crosses_doorway(grid, position, end):
                return {'action': action, 'amount': BACKUP_STEP_M}
        return None

    def sidestep_blocked_front(self, grid, plan):
        flanks = flank_ranges(grid.explorer)
        if flanks is None or min(flanks) <= DOORWAY_FLANK_MIN_M:
            return None
        pose = grid.pose
        start = [pose['x'], pose['y']]
        previous = plan.get('front_detour_from')
        if previous is not None and math.dist(previous, start) >= BACKUP_STEP_M * .6:
            return None
        yaw = pose['yaw_rad']
        reach = BACKUP_STEP_M + OVERSHOOT_M
        sides = [('left', math.pi / 2, flanks[0]), ('right', -math.pi / 2, flanks[1])]
        for action, offset, clearance in sorted(sides, key=lambda side: side[2], reverse=True):
            if clearance <= DOORWAY_FLANK_MIN_M + reach:
                continue
            dx, dy = math.cos(yaw + offset), math.sin(yaw + offset)
            swept_end = [start[0] + reach * dx, start[1] + reach * dy]
            step_end = [start[0] + BACKUP_STEP_M * dx, start[1] + BACKUP_STEP_M * dy]
            front_end = [step_end[0] + PATH_RANGE_GATE_M * math.cos(yaw), step_end[1] + PATH_RANGE_GATE_M * math.sin(yaw)]
            if (grid.body_line(start, swept_end) and grid.body_line(step_end, front_end)
                    and not self._crosses_doorway(grid, start, swept_end)
                    and not self._crosses_doorway(grid, step_end, front_end)):
                plan.setdefault('front_detour_from', start)
                return {'action': action, 'amount': BACKUP_STEP_M}
        return None

    @staticmethod
    def door_step(grid, position, points):
        """The next move when the route goes through a measured opening that is near, or Go2 stands in one.

        Returns an action, a route (cells) to the line-up point, or None when no doorway is involved."""
        p=grid.pose
        for door in grid.door_crossings:
            s,v=grid.door_frame(door,position);half=door['width']/2
            inside=abs(s)<DOOR_ZONE_M and abs(v)<=half+.05 and not door['provisional']
            along,crossing,far=0.,None,0
            for a,b in zip([position,*points[1:]],points[1:]):
                sa,sb=grid.door_frame(door,a)[0],grid.door_frame(door,b)[0]
                if sa*sb<=0 and sa!=sb:
                    f=sa/(sa-sb)
                    if abs(grid.door_frame(door,[a[0]+f*(b[0]-a[0]),a[1]+f*(b[1]-a[1])])[1])<=half+.3:
                        crossing=along+f*math.dist(a,b);far=1 if sb>sa else -1;break
                along+=math.dist(a,b)
            if crossing is None and not inside:continue
            if crossing is not None and crossing>DOOR_ENGAGE_M and not inside:continue
            # d: the way through. Towards the far side when the route crosses; otherwise out of the side Go2 is on.
            sign=far if crossing is not None else (1 if s>=0 else -1)
            d=[sign*door['normal'][0],sign*door['normal'][1]]
            u=sign*s                                   # metres past the door line, negative before it
            lat=-(position[0]-door['centre'][0])*d[1]+(position[1]-door['centre'][1])*d[0]   # left of the axis is positive
            skew=wrap(p['yaw_rad']-math.atan2(d[1],d[0]))                                    # heading left of the axis is positive
            def forward():
                # What the controller will check, read from the same scan: if the strip ahead is not clear for a doorway
                # step (a door leaf's edge, a jamb caught at a slant), shift towards the roomier side instead of asking
                # for a step that would be refused.
                ahead,left,right=(grid.explorer.get(k) for k in ('min_corridor_front_m','min_left_dist_m','min_right_dist_m'))
                if isinstance(ahead,(int,float)) and ahead<=DOOR_AHEAD_M:
                    left,right=(v if isinstance(v,(int,float)) else 9. for v in (left,right))
                    side='left' if left>right else 'right'
                    if max(left,right)>=DOOR_SHIFT_FLANK_M:return {'action':'nudge_'+side,'amount':.1,'door':door.get('name')}
                    return {'action':'align_'+side,'amount':10,'door':door.get('name')}
                amount=.5 if DOOR_ZONE_M-u>=.4 else .25
                reach=amount+.3
                steps=math.ceil(reach/(grid.res/3))
                if any(grid.cells[c]==2 for c in (grid.cell(position[0]+reach*i/steps*math.cos(p['yaw_rad']),position[1]+reach*i/steps*math.sin(p['yaw_rad'])) for i in range(steps+1))
                       if 0<=c[0]<320 and 0<=c[1]<320):
                    raise NavigationRefused('doorway_lane_not_clear')
                return {'action':'forward_doorway','amount':amount,'door':door.get('name')}
            def turn(angle):
                size=abs(math.degrees(angle))
                if size>=30:return {'action':'rotate_left' if angle>0 else 'rotate_right','amount':min(90,round(size)),'door':door.get('name')}
                return {'action':'align_left' if angle>0 else 'align_right','amount':max(5,min(25,round(size))),'door':door.get('name')}
            if door['provisional']:
                # LiDAR has not measured this opening from close up. Walk to the line-up point and face it; the
                # next look decides whether it is wide and clear enough. Nothing goes nearer on a guess.
                square=1 if d[0]*door['axis_normal'][0]+d[1]*door['axis_normal'][1]>=0 else -1     # square in front of the door, wherever the lane leans
                lineup=[door['axis_centre'][0]-DOOR_PRE_M*square*door['axis_normal'][0],door['axis_centre'][1]-DOOR_PRE_M*square*door['axis_normal'][1]]
                if u<0 and not (-u<=DOOR_PRE_M+.3 and abs(lat)<=DOOR_LINEUP_LATERAL_M) and math.dist(position,lineup)>.3:
                    cell=grid.cell(*lineup)
                    if grid.global_free(cell):
                        try:return grid.route(cell)
                        except NavigationRefused:pass
                    raise NavigationRefused('doorway_not_measured_yet')
                if u<0 and abs(skew)>math.radians(10):return turn(-skew)
                raise NavigationRefused('doorway_not_measured_yet')
            if u>=0:
                # Past the door line: straight on until clear of the jambs. Turned right round, the ordinary planner has it.
                if abs(skew)<=math.radians(35):
                    # Still between the jambs and askew to the clear line (it moves as LiDAR sees more of what is behind
                    # the door, a leaf standing part open for one): square up to it before going on.
                    if u<.3 and abs(skew)>math.radians(8):return turn(-skew)
                    return forward()
                continue
            at_line=lat+(-u)*math.tan(skew) if abs(skew)<math.radians(60) else math.inf      # where this heading meets the door line
            at_exit=lat+(DOOR_ZONE_M-u)*math.tan(skew) if abs(skew)<math.radians(60) else math.inf  # and where it leaves the jambs
            margin=max(.05,half-DOOR_BODY_HALF_M)
            aimed=abs(skew)<=math.radians(DOOR_MAX_SKEW_DEG) and abs(at_line)<=margin and abs(at_exit)<=margin
            if aimed:return forward()
            square=1 if d[0]*door['axis_normal'][0]+d[1]*door['axis_normal'][1]>=0 else -1
            lineup=[door['axis_centre'][0]-DOOR_PRE_M*square*door['axis_normal'][0],door['axis_centre'][1]-DOOR_PRE_M*square*door['axis_normal'][1]]
            if not inside and not (-u<=DOOR_PRE_M+.3 and abs(lat)<=DOOR_LINEUP_LATERAL_M) and math.dist(position,lineup)>.3:
                cell=grid.cell(*lineup)
                if grid.global_free(cell):
                    try:return grid.route(cell)
                    except NavigationRefused:pass
                continue
            to_centre=math.atan2(-lat,-u)               # heading, relative to the axis, that goes through the middle of the opening
            if abs(to_centre)<=math.radians(DOOR_MAX_SKEW_DEG-3):
                if abs(wrap(to_centre-skew))<math.radians(2.5):return forward()
                return turn(wrap(to_centre-skew))
            # Too far to one side to go through at a slant: square up to the axis, then sidestep onto it.
            if abs(skew)>math.radians(10):return turn(-skew)
            return {'action':'nudge_right' if lat>0 else 'nudge_left','amount':.25 if abs(lat)>=.2 else .1,'door':door.get('name')}
        return None

    def _crosses_doorway(self, grid, a, b):
        steps=max(1,math.ceil(math.dist(a,b)/(grid.res/3)))
        return any(grid.doorway_mask[c] for c in (grid.cell(a[0]+(b[0]-a[0])*i/steps,a[1]+(b[1]-a[1])*i/steps) for i in range(steps+1))
                   if 0<=c[0]<320 and 0<=c[1]<320)

    def _line_of_sight_target(self, grid, position, points):
        """String-pulled lookahead: farthest route point with a clear straight corridor from Go2."""
        best=None
        max_reach=self.max_forward+.5
        for pt in points[1:]:
            d=math.dist(position,pt)
            if d<.15:continue
            if d>max_reach:break
            if self._crosses_doorway(grid,position,pt):break
            if grid.line(position,pt):
                best=pt
        if best is not None:
            return best
        for pt in points[1:]:
            d=math.dist(position,pt)
            if d<.15:continue
            if d>1.25:break
            if self._crosses_doorway(grid,position,pt):break
            if grid.live_step_line(position,pt):
                best=pt
        return best if best is not None else points[min(5,len(points)-1)]

    def _straight_clear_length(self, grid, position, heading, points, distance):
        """Longest clear straight step (0.25 m increments up to self.max_forward) along ``heading``."""
        ahead=[math.cos(heading),math.sin(heading)]
        max_k=int(round(self.max_forward/.25))
        cap=distance-.25 if distance>.6 else distance
        for k in range(max_k,0,-1):
            length=round(k*.25,2)
            if length>cap+1e-9:continue
            # Ensure the straight ray tracks the planned path (no cutting corners around obstacles)
            end_pt=[position[0]+length*ahead[0],position[1]+length*ahead[1]]
            end_over=[position[0]+(length+OVERSHOOT_M)*ahead[0],position[1]+(length+OVERSHOOT_M)*ahead[1]]
            if self._crosses_doorway(grid,position,end_over):continue
            if length>=.75:
                if not grid.line(position,end_over):continue
            else:
                if not (grid.live_step_line(position,end_over) or (length==.25 and grid.live_step_line(position,end_pt) and grid.tight_line(position,end_over))):
                    continue
            # Verify the endpoint stays near the planned route (within 0.35 m of some route point)
            if min(math.dist(end_pt,pt) for pt in points)>.35:continue
            return length
        return 0.

    def forward_length(self, grid, plan, position, points, distance):
        """How far one forward step may go: the longest of 1.0, 0.75 or 0.5 m (up to the configured maximum) for
        which every condition below holds, else 0.25 m, which keeps exactly the checks it always had.

        * The route runs straight ahead for that length: every route point within it lies within 0.15 m of the
          line Go2 is facing along, so the step ends before the next turn.
        * Live LiDAR has seen the floor clear at the FULL clearance (not the aisle or doorway tiers) along the
          whole step plus OVERSHOOT_M beyond it. Measured overshoot has been 1 to 2 cm, and once 0.19 m.
        * No part of it is in or beside a doorway.
        * The nominal endpoint leaves at least OVERSHOOT_M to the goal. The checked stopping envelope
          extends to that margin, and the final approach can still use a 0.25 m step.
        """
        yaw=grid.pose['yaw_rad'];ahead=[math.cos(yaw),math.sin(yaw)]
        for length in (1.,.75,.5):
            stopping_length=length+OVERSHOOT_M
            if length>self.max_forward+1e-9 or stopping_length>distance+1e-9:continue
            straight=True
            for point in points:
                along=(point[0]-position[0])*ahead[0]+(point[1]-position[1])*ahead[1]
                across=abs(-(point[0]-position[0])*ahead[1]+(point[1]-position[1])*ahead[0])
                if along>length+grid.res:break
                if across>.15:straight=False;break
            else:
                # The route ends (or leaves the list) inside this length: the goal rule above already bounds it.
                pass
            if not straight:continue
            end=[position[0]+stopping_length*ahead[0],position[1]+stopping_length*ahead[1]]
            if not grid.line(position,end):continue
            steps=max(1,math.ceil(stopping_length/(grid.res/3)))
            if any(grid.doorway_mask[c] for c in (grid.cell(position[0]+(end[0]-position[0])*i/steps,position[1]+(end[1]-position[1])*i/steps) for i in range(steps+1))
                   if 0<=c[0]<320 and 0<=c[1]<320):continue
            return length
        return .25

    def step(self, grid, plan, action, distance, points):
        self.route_snapshot(grid, plan, points)
        if grid.allow_unseen_global and (action['action'] == 'forward' or
                (action['action'] == 'turn_and_forward' and abs(action['angle_deg']) < 2)):
            ahead = grid.explorer.get('min_corridor_front_m')
            if type(ahead) in (int, float) and 0 < ahead < PATH_RANGE_GATE_M + action['amount']:
                room = math.floor((ahead - PATH_RANGE_GATE_M + 1e-9) / BACKUP_STEP_M) * BACKUP_STEP_M
                if room >= BACKUP_STEP_M:
                    action = (dict(action, amount=room) if room > 1. else {'action': 'forward', 'amount': room})
                else:
                    action = self.sidestep_blocked_front(grid, plan)
                    if action is None and self.can_back_away(grid, plan, [grid.pose['x'], grid.pose['y']],
                                                            front_limit=PATH_RANGE_GATE_M + BACKUP_STEP_M):
                        action = self.backup_step(plan, [grid.pose['x'], grid.pose['y']])
                    if action is None:
                        raise NavigationRefused('swept_forward_corridor_not_clear')
        flanks = flank_ranges(grid.explorer)
        if flanks is not None and grid.allow_unseen_global:
            tightest = min(flanks)
            if tightest <= DOORWAY_FLANK_MIN_M:
                # Doorway maneuvers are planned around the jambs. Ordinary legs
                # reach Woof's path guard, which can pause and verify a retreat.
                if 'door' in action or action['action'] in ('forward_doorway', 'nudge_left', 'nudge_right'):
                    raise NavigationRefused('doorway_flank_too_close')
            if tightest <= FLANK_TIGHT_M and action['action'] in (
                    'rotate_left', 'rotate_right', 'align_left', 'align_right',
                    'forward', 'turn_and_forward', 'forward_doorway'):
                recenter = self.flank_recenter(grid, action, flanks)
                if recenter is not None:
                    action = recenter
        return {'schema':'wendy.go2-navigation-step.v1','plan_id':plan['id'],'map_epoch':grid.epoch,'scan_id':grid.scan_id,'pose':grid.pose,'goal_xy_m':plan['goal'],'remaining_m':round(distance,3),'arrived':False,'offered_action':action,'body_heading_qualified':plan['qualified'],'path_m':points,'read_only':True}

    @staticmethod
    def flank_recenter(grid, action, flanks):
        door = action.get('door')
        amount, required = (.1, DOOR_SHIFT_FLANK_M) if door else (.25, FLANK_ROOM_M)
        if max(flanks) < required:
            return None
        left = flanks[0] > flanks[1]
        side = 'left' if left else 'right'
        pose = grid.pose
        angle = pose['yaw_rad'] + (math.pi / 2 if left else -math.pi / 2)
        reach = amount + OVERSHOOT_M
        start = [pose['x'], pose['y']]
        end = [start[0] + reach * math.cos(angle), start[1] + reach * math.sin(angle)]
        if not grid.body_line(start, end):
            return None
        return {'action': 'nudge_' + side, 'amount': amount, 'door': door} if door else {'action': side, 'amount': amount}
