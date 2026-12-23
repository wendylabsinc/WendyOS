"""Read-only room camera detector. Never connects to robot command APIs."""
import hmac
import ipaddress
import json
import math
import os
from pathlib import Path
import ssl
import sys
import threading
import time
import uuid
from urllib.parse import urlsplit, parse_qs, quote
from urllib.request import Request, urlopen
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from navigation import Navigator, NavigationRefused
from color_proposals import green_regions
from floor_calibration import FloorCalibration
from site_camera import SiteCameraPose, scan_walls
from map_objects import MapObjects
from site_archive import read_previews
from reference_map import ReferenceMap
from go2_localization import Go2Localization
from site_route import SiteRouter, PlacementEpoch, preview_route, compose, navigation_snapshot, REASONS, MAX_PIN_UNCERTAINTY_M, doorway_approach
from site_find import pick, vlm_find, vlm_find_all, vlm_recheck, in_frame, where_summary
from site_visibility import SiteVisibility, IDENTITY, inspect_doors
from walkable_map import WalkableMap
from console import overview, Placements, site_mounts
from calibration_console import CalibrationConsole, calibration_cloud
from height_map import classify_cloud
from detector import Detector
from camera_video import CameraVideo
from registry import Registry, load_bindings, validate_frame, observation


def setting(name, default, low, high):
    value = float(os.environ.get(name, default))
    if not low <= value <= high: raise ValueError('Invalid '+name)
    return value


def credential(path):
    source = Path(path)
    if source.stat().st_mode & 0o077: raise ValueError('Credential must have mode 0600')
    token = source.read_text().strip()
    if len(token) < 32 or any(c.isspace() for c in token): raise ValueError('Invalid credential')
    return token


def origin(value):
    u = urlsplit(value)
    if (u.scheme != 'http' or u.hostname not in ('127.0.0.1', 'localhost', '::1')
            or u.username or u.password or u.path not in ('', '/') or u.query or u.fragment):
        raise ValueError('Camera source must be a fixed loopback origin')
    return value.rstrip('/')


class RoomService:
    def __init__(self):
        config_path = Path(os.environ.get('ROOM_CONFIG_FILE', '/config/rooms.json'))
        self.config = json.loads(config_path.read_text())
        rooms, cameras = load_bindings(self.config)
        selected=self.config.get('active_camera_ids',list(cameras))
        if not isinstance(selected,list) or not selected or len(selected)!=len(set(selected)) or not all(cid in cameras for cid in selected):raise ValueError('Invalid active camera selection')
        self.active_camera_ids=set(selected)
        self.tenant = self.config['tenant_id']
        self.token = credential(os.environ.get('ROOM_ACCESS_TOKEN_FILE', '/camera-config/access-token'))
        self.origins = {'native': origin(os.environ.get('ROOM_CAMERA_GATEWAY', 'http://127.0.0.1:18120')),
                        'lan': origin(os.environ.get('ROOM_LAN_GATEWAY', 'http://127.0.0.1:18121'))}
        self.relay_tls = None
        if any(cameras[cid].get('source') == 'relay' for cid in selected):
            relay = config_path.parent / 'camera-relay'
            relay_config = json.loads((relay / 'relay.json').read_text())
            relay_ip = ipaddress.IPv4Address(relay_config['address'])
            relay_port = relay_config.get('port', 18124)
            if (not any(relay_ip in ipaddress.IPv4Network(network) for network in ('10.0.0.0/8','172.16.0.0/12','192.168.0.0/16'))
                    or type(relay_port) is not int or not 1024 <= relay_port <= 65535):
                raise ValueError('Expected a private camera relay address and port')
            self.origins['relay'] = f'https://{relay_ip}:{relay_port}'
            key = relay / 'client-key.pem'
            if key.stat().st_mode & 0o077:
                raise ValueError('Camera relay key must be private')
            self.relay_tls = ssl.create_default_context(cafile=str(relay / 'ca.pem'))
            self.relay_tls.load_cert_chain(relay / 'client.pem', key)
        # Up to 3 s for the fixed room cameras: at 2048x1536 they send about one frame a second (Oliver, 2 Dec 2026).
        self.max_receive_age_ms = setting('ROOM_MAX_RECEIVE_AGE_MS', '1000', 50, 3000)
        self.find_frame_wait_s = setting('ROOM_FIND_FRAME_WAIT_S', '0', 0, 15)
        self.poll_s = setting('ROOM_POLL_INTERVAL_S', '1', .5, 10)
        self.registry = Registry(rooms, cameras, max_age_s=setting('ROOM_EVIDENCE_TTL_S', '5', 1, 10))
        self.detector = Detector(os.environ.get('ROOM_YOLO_MODEL', '/models/yolo11n.onnx'),
                                 confidence=setting('ROOM_YOLO_CONFIDENCE', '.4', .1, .95), require_gpu=False)
        rooms['_current_room']=self.config.get('current_room')
        rooms['_current_map_epoch']=self.config.get('current_map_epoch')
        reference_config = os.environ.get('ROOM_REFERENCE_MAP_CONFIG')
        self.reference_map = ReferenceMap.from_config(reference_config) if reference_config else None
        # How far from a small pinned object a route stops, metres. 0 keeps the built-in 0.25 to 0.50 m, which puts
        # the object under Go2's nose. When Go2's own camera approach finishes the run (Hermes
        # ROBOT_ARRIVAL_ENDING=approach_lie_down) the object has to stay in the front camera's view, so stop further back.
        standoff = setting('ROOM_OBJECT_STANDOFF_M', '0', 0, 1.5)
        if standoff:
            if standoff < .5: raise ValueError('Invalid ROOM_OBJECT_STANDOFF_M')
            import site_route
            site_route.OBJECT_STANDOFFS_M = (standoff, standoff + .1, standoff + .2, standoff - .1, standoff - .2)
        # Longest forward step the route stepper may offer, metres (0.25 to 1.0). Turn down without a rebuild.
        self.turn_and_go = os.environ.get('ROOM_NAV_TURN_AND_GO', '0') == '1'
        self.max_forward_m = setting('ROOM_NAV_MAX_FORWARD_M', '2.5' if self.turn_and_go else '1', .25, 2.5 if self.turn_and_go else 1)
        self.navigation = Navigator(self.read_map, rooms, clearance=setting('ROOM_NAV_CLEARANCE_M', '.55', .55, 1), radius=setting('ROOM_NAV_RADIUS_M', '2', .5, 3), heading_tolerance_deg=setting('ROOM_NAV_HEADING_TOLERANCE_DEG','20',15,25), max_forward_m=self.max_forward_m, turn_and_go=self.turn_and_go)
        self.navigation_lock = threading.Lock()
        calibration_dir = Path(os.environ.get('ROOM_CONFIG_FILE','/config/rooms.json')).parent/'floor-calibrations'
        self.floor_max_error=setting('ROOM_FLOOR_MAX_ERROR_M','.15',.01,.15)
        calibrations = {}
        for camera_id in cameras:
            path = calibration_dir/(camera_id+'.json')
            if path.is_file():
                calibration = FloorCalibration(json.loads(path.read_text()),max_error_m=self.floor_max_error)
                if calibration.camera_id != camera_id:
                    raise ValueError('Floor calibration camera mismatch')
                calibrations[camera_id] = calibration
        # A camera posed in its imported scan pins objects in scan coordinates,
        # with no Go2 map epoch. It replaces an epoch-bound floor calibration.
        self.camera_scan_epochs = {}
        pose_dir = calibration_dir.parent/'site-camera-poses'
        for camera_id, camera in cameras.items():
            path = pose_dir/(camera_id+'.json')
            if path.is_file():
                try:
                    pose = SiteCameraPose(json.loads(path.read_text()))
                    if pose.camera_id != camera_id or camera.get('reference_site_id') != pose.site_id:
                        raise ValueError('Site camera pose does not match the camera or its scan')
                except (ValueError, KeyError, OSError) as problem:
                    print(f'[site-camera-pose] skipping {camera_id}: {problem}', file=sys.stderr, flush=True)
                    continue
                calibrations[camera_id] = pose
                self.camera_scan_epochs[camera_id] = pose.map_epoch
        self.map_objects = MapObjects(calibrations, path=calibration_dir.parent/'map-objects.json', ttl_s=self.registry.max_age_s)
        # A restart starts with an empty map of objects: pins from an earlier session are positions
        # nobody has looked at since. ROOM_OBJECT_PINS_ON_START=keep restores the old behaviour.
        self.pins_cleared_at_start = None
        if os.environ.get('ROOM_OBJECT_PINS_ON_START', 'clear') != 'keep':
            self.pins_cleared_at_start = self.map_objects.clear()
        self.site_preview_dir=Path(os.environ.get('ROOM_SITE_IMPORT_DIR',str(calibration_dir.parent/'imported-sites')))
        # Scan walls let a posed camera refuse proposals that are not on the floor (a wall TV).
        if self.camera_scan_epochs:
            try:scans={(site['site_id'],site['model_revision'],site['model_sha256']):site for site in read_previews(self.site_preview_dir)}
            except (ValueError,OSError):scans={}
            for camera_id in self.camera_scan_epochs:
                pose=calibrations[camera_id];scan=scans.get((pose.site_id,pose.model_revision,pose.model_sha256))
                if scan:pose.walls=scan_walls(scan)
        self.placements=Placements(Path(os.environ.get('ROOM_CONFIG_FILE','/config/rooms.json')).parent/'camera-placements.json', cameras)
        self.calibration_console=CalibrationConsole(calibration_dir,max_error_m=self.floor_max_error,ttl_s=setting('ROOM_CALIBRATION_SESSION_TTL_S','900',60,3600))
        self.calibration_lock=threading.Lock()
        # Opt-in operator display only. It never feeds read_map(), routing or calibration.
        self.g1_localization = None
        self.g1_site = None
        if g1_lidar_url := os.environ.get('ROOM_G1_LIDAR_URL'):
            from g1_site_localization import G1SiteLocalization
            wanted = os.environ.get('ROOM_GO2_LOCALIZATION_SITE_ID', '').lower()
            sites = [site for site in read_previews(self.site_preview_dir) if not wanted or site['site_id'] == wanted]
            if len(sites) != 1:
                raise ValueError('g1_localization_site_not_unique')
            self.g1_site = sites[0]
            tiebreak = self.g1_camera_tiebreak if os.environ.get('ROOM_G1_CAMERA_TIEBREAK', '1') == '1' else None
            self.g1_localization = G1SiteLocalization(sites[0], g1_lidar_url,
                                                       doors_path=calibration_dir.parent/'site-doorways.json',
                                                       camera_tiebreak=tiebreak)
        self.go2_localization=None
        self.go2_localization_error=None
        self.walkable_map=None
        if os.environ.get('ROOM_GO2_LOCALIZATION','off')=='display':
            try:
                wanted=os.environ.get('ROOM_GO2_LOCALIZATION_SITE_ID','').lower()
                sites=[site for site in read_previews(self.site_preview_dir) if not wanted or site['site_id']==wanted]
                if len(sites)!=1:raise ValueError('localization_site_not_unique')
                self.go2_localization=Go2Localization(sites[0],lambda:self.read_map('/mapping/points',limit=1500000),
                                                      state_path=calibration_dir.parent/'go2-localization.json',
                                                      doors_path=calibration_dir.parent/'site-doorways.json',
                                                      fetch_pose=lambda:self.read_map('/mapping/status',limit=20000))
                # Read-only route preview on the same scan. No plan, epoch or command leaves it.
                self.site_router=SiteRouter(sites[0],clearance=setting('ROOM_NAV_CLEARANCE_M','.55',.55,1),
                                            pose_margin_m=setting('ROOM_SITE_ROUTE_POSE_MARGIN_M','.15',.05,.3),
                                            allow_unseen_global=(os.environ.get('ROOM_CROSS_ROOM_NAVIGATION','1')=='1'),
                                            min_door_width_m=setting('ROOM_DOORWAY_MIN_FREE_WIDTH_M','.7',.6,2))
                if os.environ.get('ROOM_WALKABLE_MAP','1')=='1':
                    self.walkable_map=WalkableMap(self.site_router,
                                                  ttl_s=setting('ROOM_WALKABLE_OBSTACLE_TTL_S','20',3,120),
                                                  cell_m=setting('ROOM_WALKABLE_CELL_M','0.30',.1,.6))
                self.site_legs_per_go=int(setting('ROOM_SITE_NAV_LEGS_PER_GO','12',1,40))
                self.site_epochs=PlacementEpoch(self.site_router.identity)
                self.site_route_lock=threading.Lock();self.site_doors=None
                # Opt-in, default off: lets the placement drive routing. Without it this stays a preview.
                self.site_navigation=os.environ.get('ROOM_SITE_NAVIGATION','0')=='1'
                self.site_max_route_m=setting('ROOM_SITE_NAV_MAX_ROUTE_M','10',1,12)
                if self.site_navigation:
                    # A placement saved by an earlier run may belong to a mapper map that no longer exists.
                    # Before it can steer Go2 it has to be found again on the map the mapper has now.
                    self.go2_localization.transform=None;self.go2_localization.state='waiting';self.go2_localization.confidence=None
            except (ValueError,OSError,KeyError) as problem:
                self.go2_localization_error=str(problem) if isinstance(problem,ValueError) else 'localization_site_unavailable'
        self.console_lock=threading.Lock()
        # Tallest surface (metres above the floor) an object reported as on furniture or a wall is assumed to be on.
        self.vlm_raised_max_m=min(2.,max(.2,float(os.environ.get('ROOM_VLM_RAISED_MAX_M','0.8'))))
        # How long an offered set of candidates ("which chair?") can still be chosen from, seconds.
        self.find_choices={};self.find_choice_ttl_s=min(1800.,max(30.,float(os.environ.get('ROOM_FIND_CHOICE_TTL_S','600'))))
        self.last_console_map=None
        self.raw_images={}
        self.visibility_lock = threading.Lock()
        self.door_check_lock = threading.Lock()
        self.visibility = {}
        self.cloud_lock=threading.Lock()
        self.cloud_cache=None
        self.cloud_received_mono=0
        self.lock = threading.Lock()
        self.stopping = threading.Event()
        self.video = {cid: CameraVideo(lambda camera=cameras[cid]: self.video_frame(camera),
                                       max_age_s=self.max_receive_age_ms/1000)
                      for cid in self.active_camera_ids if cameras[cid].get('source') == 'relay'}

    def read_map(self,path="/navigation/snapshot",limit=250000,raw=False,*,include_navigation_ranges=True):
        target=os.environ.get('ROOM_GO2_URL','http://192.168.0.202:18113').rstrip('/')
        if target not in ('http://192.168.0.202:18113', 'http://10.10.20.82:18113'):
            raise NavigationRefused('Go2 origin not qualified')
        key=os.environ.get('ROOM_GO2_ACCESS_TOKEN','')
        if len(key)<32: raise NavigationRefused('map_credential_missing')
        from urllib.request import HTTPRedirectHandler,build_opener
        class NoRedirect(HTTPRedirectHandler):
            def redirect_request(self,*args,**kwargs):return None
        if path not in ('/navigation/snapshot','/mapping/cloud','/mapping/points','/mapping/status'):raise ValueError('Unknown map source path')
        # raw: the mapper's own snapshot in its own frame, for the placement composer itself.
        if path=='/navigation/snapshot' and not raw and getattr(self,'site_navigation',False):
            return self.placement_snapshot(include_navigation_ranges=include_navigation_ranges)
        request=Request(target+path,headers={'Authorization':'Bearer '+key})
        started=time.monotonic()
        with build_opener(NoRedirect).open(request,timeout=3) as r: payload=r.read(limit+1)
        if len(payload)>limit:raise NavigationRefused('map_too_large')
        data=json.loads(payload)
        if isinstance(data.get('age_s'),(int,float)):data['age_s']+=time.monotonic()-started
        if path == '/navigation/snapshot' and not raw and getattr(self, 'reference_map', None):
            compose_started = time.monotonic()
            self.reference_input = {'pose':dict(data.get('pose',{})), 'source_map_epoch':data.get('map_epoch'),
                                    'age_s':data.get('age_s'), 'received':compose_started}
            try:
                data = self.reference_map.compose(data)
                self.reference_error = None
                self.reference_pose = dict(data['pose'])
            except NavigationRefused as error:
                self.reference_error = str(error)
                self.reference_pose = None
                raise
            data['age_s'] += time.monotonic() - compose_started
        return data

    def navigate(self,operation,data):
        with self.navigation_lock:
            if operation=='options':
                result=self.navigation.options(data.get('room_id'))
                try:
                    cloud=self.cloud()
                    if cloud['map_epoch']==result['map_epoch']:
                        result['height_evidence']={'map_epoch':cloud['map_epoch'],'floor':cloud['floor'],**cloud['height_summary'],'source':'historical accumulated Hesai 3D cloud','capture_age_s':None,'authority':'room geometry and obstacle avoidance only; never target detection or verification'}
                except Exception:result['height_evidence']={'status':'unavailable','authority':'no clearance or object identity'}
                return result
            if operation=='plan':return self.navigation.plan(data['option_id'],data['map_epoch'],data['room_id'],data['offer_id'])
            if operation=='progress':
                self.hold_placement()
                plan=self.navigation.plans.get(data['plan_id'])
                if plan and plan.get('mapped_object_id'):
                    with self.lock:self.check_object_route(plan)
                return self.navigation.progress(data['plan_id'])
            raise ValueError('Unknown planning operation')

    def hold_placement(self):
        """Keep the placement fixed while a plan is being walked: called when a plan is issued and on every
        step read, for longer than one controller action can take."""
        hold=getattr(getattr(self,'go2_localization',None),'hold',None)
        if hold and getattr(self,'site_navigation',False):hold(30)

    def _camera_door_evidence(self):
        router = getattr(self, 'site_router', None)
        vlock = getattr(self, 'visibility_lock', None)
        if not router or vlock is None:
            return {}
        key = tuple(router.identity[field] for field in IDENTITY)
        with vlock:
            vis = (getattr(self, 'visibility', None) or {}).get(key)
            return dict(vis.evidence) if vis and getattr(vis, 'evidence', None) else {}

    def walkable_map_snapshot(self):
        """Live Go2-footprint Walkable Ground Pixel Map fused from scan, cameras, and live LiDAR."""
        wmap = getattr(self, 'walkable_map', None)
        if wmap is None or not getattr(self, 'go2_localization', None) or not getattr(self, 'site_router', None):
            raise KeyError('/v1/console/walkable-map')
        import base64
        import numpy as np
        live = None
        transform = None
        pose_xy = None
        doors = list(self.go2_localization.field.doors)
        try:
            placement = self.go2_localization.navigation_input()
            tf = placement.get('transform')
            if placement.get('state') == 'placed' and tf is not None and not placement.get('link_down'):
                if placement.get('source') is not None:
                    with self.site_route_lock:
                        key = (id(placement['source']), json.dumps(tf, sort_keys=True))
                        if not self.site_doors or self.site_doors[0] != key:
                            self.site_doors = (key, self.go2_localization.field.door_states(placement['source'], tf))
                        doors = list(self.site_doors[1])
                source = self.read_map('/navigation/snapshot', raw=True)
                if isinstance(source, dict) and source.get('schema') == 'wendy.go2-map.v1':
                    raw = base64.b64decode(source['grid']['data'])
                    if len(raw) == 320 * 320:
                        live = np.frombuffer(raw, dtype=np.uint8).reshape(320, 320)
                        transform = tf
                        c, s = math.cos(tf['yaw_rad']), math.sin(tf['yaw_rad'])
                        px, py = float(source['pose']['x']), float(source['pose']['y'])
                        pose_xy = [c * px - s * py + tf['translation_xy_m'][0],
                                   s * px + c * py + tf['translation_xy_m'][1]]
        except Exception:
            pass
        return wmap.snapshot(doors, live=live, transform=transform, pose_xy=pose_xy,
                             camera_evidence=self._camera_door_evidence())

    def door_poll(self):
        """Background loop refreshing camera-visible doorway open/closed verdicts via local Qwen VLM."""
        interval = setting('ROOM_DOOR_POLL_S', '30', 10, 300)
        if self.stopping.wait(4):
            return
        while not self.stopping.is_set():
            try:
                router = getattr(self, 'site_router', None)
                if router is not None:
                    self.site_visibility({**router.identity, 'refresh_doors': True, 'summary': True})
            except Exception:
                pass
            self.stopping.wait(interval)

    def site_inputs(self):
        """Placement, the mapper's fresh atomic snapshot and door states: everything a scan route is planned from."""
        if not getattr(self,'go2_localization',None) or not getattr(self,'site_router',None):raise NavigationRefused('go2_placement_not_enabled')
        placement=self.go2_localization.navigation_input()
        try:source=self.read_map('/navigation/snapshot',raw=True)
        except NavigationRefused:raise
        except Exception:source=None
        # The mapper starts a new map (new origin) under a new epoch. A placement made on the old one is void,
        # even when the scan counter has already passed its old value and the restart would otherwise go unseen.
        epoch=source.get('map_epoch') if isinstance(source,dict) else None
        if epoch:
            before,self.site_mapper_epoch=getattr(self,'site_mapper_epoch',None),epoch
            if before not in (None,epoch):
                with self.go2_localization.lock:
                    self.go2_localization.transform=None;self.go2_localization.state='locating';self.go2_localization.confidence=None
                self.site_epochs.void()
                raise NavigationRefused('go2_mapper_restarted')
        with self.site_route_lock:
            doors=[]
            if placement['source'] is not None and placement['transform'] is not None:
                key=(id(placement['source']),json.dumps(placement['transform'],sort_keys=True))
                if not self.site_doors or self.site_doors[0]!=key:
                    self.site_doors=(key,self.go2_localization.field.door_states(placement['source'],placement['transform']))
                doors=self.site_doors[1]
        wmap = getattr(self, 'walkable_map', None)
        if wmap is not None and doors:
            pose_xy = None
            tf = placement.get('transform')
            sp = source.get('pose') if isinstance(source, dict) else None
            if tf is not None and isinstance(sp, dict) and 'x' in sp and 'y' in sp:
                c, s = math.cos(tf['yaw_rad']), math.sin(tf['yaw_rad'])
                pose_xy = [c * float(sp['x']) - s * float(sp['y']) + tf['translation_xy_m'][0],
                           s * float(sp['x']) + c * float(sp['y']) + tf['translation_xy_m'][1]]
            doors = wmap.fuse_doors(doors, camera_evidence=self._camera_door_evidence(), pose_xy=pose_xy)
        return placement,source,doors

    def placement_snapshot(self, *, include_navigation_ranges=True):
        """The scan-frame map served to the navigation path while ROOM_SITE_NAVIGATION=1."""
        # The mapper's live ranges round the body (ahead, beside, behind) are in its status, not its snapshot. The
        # planner uses them to avoid offering a move the controller would refuse; without them it plans as before.
        # Read before the snapshot so the snapshot itself is as fresh as it can be when it is planned on.
        ranges=None
        if include_navigation_ranges:
            try:
                status=self.read_map('/mapping/status',limit=20000)
                if isinstance(status,dict) and isinstance(status.get('status'),dict):status=status['status']     # the bridge wraps it
                found=status.get('explorer') if isinstance(status,dict) else None
                if isinstance(found,dict) and isinstance(status.get('age_s'),(int,float)) and 0<=status['age_s']<=.6:
                    ranges={k:v for k,v in found.items() if k.startswith('min_')}
            except Exception:pass
        placement,source,doors=self.site_inputs()
        started=time.monotonic()
        with self.site_route_lock:
            composed=compose(self.site_router,self.site_epochs,placement,source,doors)
            data=navigation_snapshot(self.site_router,composed)
            data['calibration_basis'] = {**composed['transform'], 'source_map_epoch': source['map_epoch'],
                                         'uncertainty_m': self.site_router.pose_margin}
        if ranges:data['explorer']={**(data.get('explorer') or {}),**ranges}
        data['age_s']+=time.monotonic()-started
        return data

    def site_find(self, label):
        """Pin a named object from the current room-camera proposals, with no model in the loop.
        Returns (pin or None, reason, what the cameras see on the floor)."""
        if not isinstance(label,str) or not 1<=len(label.strip())<=80:raise ValueError('Invalid object label')
        epochs=getattr(self,'camera_scan_epochs',{})
        with self.lock:
            observations=[]
            for cid in sorted(self.active_camera_ids):
                if cid not in epochs:continue
                try:observations.append(self.registry.get(cid))
                except (ValueError,KeyError):continue
            choice,seen=pick(label,observations)
            if not choice:return None,'object_not_seen',seen
            try:pin=self.map_objects.locate({**choice,'label':label.strip()},epochs[choice['camera_id']])
            except ValueError as problem:
                return None,'object_view_stale' if 'expired' in str(problem) else 'object_not_seen',seen
        position=pin['map_position']
        if position.get('frame')!='site' or any(position.get(k)!=v for k,v in self.site_router.identity.items() if k!='model_sha256'):
            return None,'object_not_seen',seen
        # Too loosely placed to keep a safe distance from: shown as a pin by the cameras, never walked to.
        # Operator decision, 30 November: no certainty limit for driving. Go2 stops at the edge of where the
        # object may be (clearance + uncertainty), so a vaguer pin just means stopping further back.
        if not 0<=pin['uncertainty_m']<=MAX_PIN_UNCERTAINTY_M:return None,'object_position_too_uncertain',seen
        return pin,None,seen

    @staticmethod
    def pin_target(pin):
        return {'object_id':pin['object_id'],'label':pin['label'],'xy_m':[pin['map_position']['x_m'],pin['map_position']['y_m']],'uncertainty_m':pin['uncertainty_m']}

    def site_route(self, data):
        """preview: the route Go2 would take to a clicked scan point, or why not. find: pin a named object from the
        room cameras (no model) and preview a route to a viewpoint short of it. plan: either, as a plan the
        navigation path can follow; only with ROOM_SITE_NAVIGATION=1. None of them sends a robot command."""
        operation=data.get('operation')
        if operation not in ('preview','plan','find'):raise ValueError('Unknown site route operation')
        enabled=bool(getattr(self,'site_navigation',False))
        if operation=='plan' and not enabled:raise NavigationRefused('click_navigation_not_enabled')
        if not getattr(self,'go2_localization',None) or not getattr(self,'site_router',None):raise NavigationRefused('go2_placement_not_enabled')
        target=None
        vlm_large_pin=None
        if operation=='find' or data.get('object_id') is not None:
            pin = None
            if operation in ('preview', 'plan') and data.get('object_id'):
                # Honour a fresh VLM-verified pin (< 90 s) directly instead of falling back to the no-model heuristic.
                with self.lock:
                    targets = getattr(getattr(self, 'map_objects', None), 'targets', ())
                    cand = next((r for r in reversed(targets) if r.get('object_id') == data['object_id']), None)
                if cand and cand.get('source', {}).get('model_checked') is True:
                    source_camera = cand['source']['camera_id']
                    pose = self.map_objects.calibrations.get(source_camera)
                    position = cand['map_position']
                    if (not 0 <= time.time() - cand['last_seen'] <= 90 or source_camera not in self.active_camera_ids
                            or getattr(pose, 'identity', None) != cand.get('calibration_id')
                            or position.get('site_id') != data.get('site_id')
                            or position.get('model_revision') != data.get('model_revision')
                            or cand['label'].casefold() != str(data.get('label')).casefold()):
                        raise NavigationRefused('object_changed_since_preview')
                    pin = cand
            if pin is None:
                # Always a fresh look: a non-VLM pin from an earlier request is never driven to.
                pin,reason,seen=self.site_find(data.get('label'))
                if operation=='find' and not pin:
                    return {'schema':'wendy.go2-find-route.v1','read_only':True,'model_checked':False,'label':data['label'].strip(),'found':False,
                            'reason':reason,'seen':seen[:32],'object':None,'preview':None}
                if not pin:raise NavigationRefused(reason)
                if operation in ('preview', 'plan') and pin['object_id']!=data['object_id']:raise NavigationRefused('object_changed_since_preview')
            if pin.get('source', {}).get('model_checked') is True and float(pin.get('uncertainty_m', 0)) > .25:
                vlm_large_pin=pin
            else:
                target=self.pin_target(pin)
        placement,source,doors=self.site_inputs()
        with self.site_route_lock:
            if vlm_large_pin is not None:
                preview,target=self._large_vlm_preview(vlm_large_pin,data,placement,source,doors,enabled)
            else:
                preview=preview_route(self.site_router,self.site_epochs,placement,source,doors,data,motion_enabled=enabled,max_route_m=self.site_max_route_m,target=target,legs_per_go=getattr(self,'site_legs_per_go',12),max_forward_m=getattr(self,'max_forward_m',1.))
                if target is not None:
                    preview,target=self._approach(preview,target,data,placement,source,doors,enabled)
        if operation=='preview':return preview
        if operation=='find':
            return {'schema':'wendy.go2-find-route.v1','read_only':True,'model_checked':False,'label':data['label'].strip(),'found':True,'reason':None,'seen':seen[:32],
                    'object':{'object_id':pin['object_id'],'label':pin['label'],'map_position':{'x_m':pin['map_position']['x_m'],'y_m':pin['map_position']['y_m']},
                              'uncertainty_m':pin['uncertainty_m'],'last_seen':pin['last_seen']},'preview':preview}
        if preview['status']!='route':raise NavigationRefused(preview['reason'])
        if preview['motion_blockers']:raise NavigationRefused(preview['motion_blockers'][0])
        self.hold_placement()
        with self.navigation_lock:
            try:
                plan=self.navigation.point_plan(preview['goal_xy_m'],self.navigation.map(),self.site_max_route_m,
                                                target={**target,'keep_clear_m':preview['target']['keep_clear_m']} if target else None)
            except NavigationRefused as problem:raise NavigationRefused(REASONS.get(str(problem),str(problem)))
        return {**plan,'schema':'wendy.go2-site-plan.v1',**self.site_router.identity,'clicked_goal_xy_m':preview['goal_xy_m'],
                'length_m':preview['length_m'],'clearance_m':preview['clearance_m'],'pose_basis':preview['pose_basis'],
                **({'target':preview['target']} if target else {})}

    def _approach(self, preview, target, data, placement, source, doors, enabled):
        """An object past a door Go2 cannot use: plan to that door and face the object instead, marked as partial."""
        if preview is None or preview.get('status') == 'route' or target is None:
            return preview, target
        partial = doorway_approach(self.site_router, self.site_epochs, placement, source, doors, data, preview, target['xy_m'],
                                   motion_enabled=enabled, max_route_m=self.site_max_route_m, legs_per_go=getattr(self, 'site_legs_per_go', 12), max_forward_m=getattr(self, 'max_forward_m', 1.))
        if partial is None:
            return preview, target
        partial['target'] = {'object_id': target['object_id'], 'label': target['label'], 'xy_m': list(target['xy_m']),
                             'standoff_m': partial['partial']['distance_to_object_m'], 'keep_clear_m': 0.0}
        return partial, {**target, 'keep_clear_m': 0.0}

    def _large_vlm_preview(self, pin, data, placement, source, doors, enabled):
        """Find the closest safe floor viewpoint in front of a large VLM object and attach target metadata so Go2 faces it."""
        cid = pin.get('source', {}).get('camera_id')
        pose = self.map_objects.calibrations.get(cid) if cid else None
        anchor = pin.get('source', {}).get('contact_xy_m') or [pin['map_position']['x_m'], pin['map_position']['y_m']]
        cam_xy = [pose.centre[0], -pose.centre[2]] if pose and hasattr(pose, 'centre') else anchor
        toward = math.atan2(cam_xy[1] - anchor[1], cam_xy[0] - anchor[0])
        preview = None
        best_refusal = None
        chosen_standoff = 0.0
        refusal_priority = {'doorway_too_narrow': 0, 'doorway_obstructed': 0, 'route_needs_door_not_known_open': 0, 'goal_not_seen_by_lidar': 1, 'no_known_free_route': 2, 'goal_on_lidar_obstacle': 3}
        # Refusals about where Go2 stands, not about the viewpoint: no other viewpoint can change them, and the caller
        # has to see them as they are (a boxed-in Go2 can step aside; a stale map cannot be routed on at all).
        about_start = {'go2_too_close_to_obstacle_or_unseen_floor', 'go2_not_placed', 'map_stale', 'go2_pose_stale', 'go2_map_stale', 'localization_unhealthy', 'go2_slam_unhealthy'}
        # Up to 73 previews. With no route to any of them that took most of a minute under the route lock, and every
        # other request waited behind it. The search stops after a few seconds and reports the best refusal so far.
        started = time.monotonic()
        budget_s = float(getattr(self, 'viewpoint_search_s', 4.0))
        # Stand a body length short of the object first. A viewpoint on or beside the pin (the old first choice) left
        # Go2 turning left and right to "face" something 0.2 m away until its leg budget ran out; nearer viewpoints
        # are only tried when nothing further out can be reached.
        # About a metre first: a model pin is good to 0.3-0.4 m, and from 0.6 m that much sideways error turned Go2 30
        # degrees off the object, so its front camera looked past a tissue box 0.7 m away (live, 2 Dec 2026).
        for standoff in (1.05, 0.80, 1.30, 0.60, 0.45, 0.30, 0.0):
            angles = (0,) if standoff == 0.0 else (0, 25, -25, 50, -50, 80, -80, 110, -110, 145, -145, 180)
            if preview is None and best_refusal is not None and time.monotonic() - started > budget_s:
                break
            for turn in angles:
                if best_refusal is not None and time.monotonic() - started > budget_s:
                    break
                ang = toward + math.radians(turn)
                cand = [round(anchor[0] + standoff * math.cos(ang), 3), round(anchor[1] + standoff * math.sin(ang), 3)]
                req = {'site_id': data['site_id'], 'model_revision': data['model_revision'], 'goal_xy_m': cand}
                p = preview_route(self.site_router, self.site_epochs, placement, source, doors, req,
                                  motion_enabled=enabled, max_route_m=self.site_max_route_m, legs_per_go=getattr(self, 'site_legs_per_go', 12), max_forward_m=getattr(self, 'max_forward_m', 1.))
                if p.get('status') == 'route':
                    preview = p
                    chosen_standoff = standoff
                    break
                if p.get('reason') in about_start:
                    best_refusal = p
                    started = -1e9        # ends the search: every remaining viewpoint would be refused the same way
                    break
                if best_refusal is None or refusal_priority.get(p.get('reason'), 9) < refusal_priority.get(best_refusal.get('reason'), 9):
                    best_refusal = p
            if preview is not None:
                break
        preview = preview or best_refusal
        target = {'object_id': pin['object_id'], 'label': pin['label'], 'xy_m': [float(anchor[0]), float(anchor[1])],
                  'uncertainty_m': float(pin.get('uncertainty_m') or 0.0), 'keep_clear_m': 0.0}
        if preview is not None:
            preview['target'] = {'object_id': pin['object_id'], 'label': pin['label'], 'xy_m': list(target['xy_m']),
                                 'standoff_m': chosen_standoff, 'keep_clear_m': 0.0}
        return self._approach(preview, target, data, placement, source, doors, enabled)

    def selected_site(self, data):
        sites = read_previews(self.site_preview_dir)
        matches = [site for site in sites if all(data.get(key, site[key]) == site[key] for key in IDENTITY)]
        if len(matches) != 1:
            raise ValueError('site_or_model_revision_not_available')
        return matches[0]

    @staticmethod
    def pose_matches(pose, site):
        return isinstance(pose, SiteCameraPose) and all(getattr(pose, key) == site[key] for key in IDENTITY)

    def g1_camera_tiebreak(self, candidates, odom_xy, odom_yaw):
        """Use fresh calibrated room-camera frames to choose among competing G1 LiDAR fits."""
        from g1_site_localization import CAMERA_TIEBREAK_FRAME_MAX_AGE_S, select_camera_tiebreak
        site = getattr(self, 'g1_site', None)
        if site is None:
            return {'status': 'no_site', 'winner': None, 'checked': []}
        now = time.time()
        cameras = []
        with self.lock:
            for cid in sorted(self.active_camera_ids):
                pose = self.map_objects.calibrations.get(cid)
                if not self.pose_matches(pose, site):
                    continue
                # Match vlm_find_route: 1 fps cameras transiently set registry.errors='ValueError'
                # ("Camera frame not advancing") while their cached frame is still <2 s old.
                frame = self.registry.frames.get(cid)
                raw = self.raw_images.get(cid)
                if not frame or not raw or not raw.get('data_url'):
                    continue
                received = float(frame.get('source_received_at') or 0)
                if not (0 <= now - received <= CAMERA_TIEBREAK_FRAME_MAX_AGE_S):
                    continue
                cam_meta = self.registry.cameras.get(cid, {})
                cameras.append({
                    'camera_id': cid,
                    'camera_name': cam_meta.get('name') or cid,
                    'pose': pose,
                    'frame_id': frame['frame_id'],
                    'source_received_at': received,
                    'raw_data_url': raw['data_url'],
                })
        return select_camera_tiebreak(candidates, odom_xy, odom_yaw, cameras)

    def site_visibility(self, data):
        site = self.selected_site(data)
        key = tuple(site[field] for field in IDENTITY)
        localizer = self.go2_localization
        localization = localizer.status() if localizer else {}
        matches = all(localization.get(field) == site[field] for field in IDENTITY)
        age = localization.get('age_s')
        lidar_fresh = (matches and localization.get('state') == 'placed' and age is not None
                       and 0 <= age <= 4 and not (localization.get('link') or {}).get('down'))
        lidar = {door['id']: door['state'] for door in localization.get('doors', [])} if lidar_fresh else {}
        with self.lock:
            poses = [pose for cid, pose in sorted(self.map_objects.calibrations.items())
                     if cid in self.active_camera_ids and self.pose_matches(pose, site)]
        with self.visibility_lock:
            if key not in self.visibility:
                configured = localizer.field.doors if localizer and matches else ()
                self.visibility[key] = SiteVisibility(site, configured)
            visibility = self.visibility[key]
            visibility.update(poses)
            last_key = visibility.last_key
            views = list(visibility.views)
            refresh = data.get('refresh_doors') is True and (data.get('force_doors') is True or time.time() - (visibility.checked_at or 0) >= 25)
        if refresh and self.door_check_lock.acquire(blocking=False):
            try:
                frames = {}
                with self.lock:
                    for cid in {view['camera_id'] for view in views}:
                        try:
                            row = self.registry.get(cid)
                            frames[cid] = {**row, 'image': dict(self.raw_images[cid])}
                        except (ValueError, KeyError):
                            continue
                try:
                    evidence = inspect_doors(views, frames)
                except (OSError, ValueError, KeyError, TypeError, IndexError):
                    evidence = None
                with self.visibility_lock:
                    if visibility.last_key == last_key:
                        visibility.checked_at = time.time()
                        if evidence is not None:
                            visibility.evidence = evidence
            finally:
                self.door_check_lock.release()
        with self.visibility_lock:
            result = visibility.snapshot(lidar)
        point = data.get('point_xy_m')
        if point is not None:
            if (not isinstance(point, list) or len(point) != 2 or any(
                    type(v) not in (int, float) or not math.isfinite(v) or abs(v) > 100 for v in point)):
                raise ValueError('Invalid site point')
            radius = result['coverage']['cell_m'] / 2 + .001
            result['point_coverage'] = {'xy_m': point, 'camera_ids': [camera['camera_id']
                for camera in result['coverage']['cameras'] if any(abs(x - point[0]) <= radius and
                abs(y - point[1]) <= radius for x, y in camera['cells'])]}
        if data.get('summary') is True:
            result['coverage'] = {**result['coverage'], 'cameras': [
                {k: v for k, v in camera.items() if k != 'cells'} for camera in result['coverage']['cameras']]}
        return result

    def _vlm_locate_request(self, vlm, label):
        """The pin request for one confirmed camera match, and where its box meets the floor."""
        cid = vlm['camera_id']
        with self.lock:
            pose = self.map_objects.calibrations.get(cid)
        box = list(vlm['box'])
        # If a tall object (e.g. standing humanoid, shelf, or wall-adjacent TV) has its bottom box edge
        # slightly above the floor so the ray hits just behind a wall/pillar, step the contact pixel down
        # along the vertical ray until it lands on the floor directly in front of the wall.
        if pose and hasattr(pose, 'floor') and hasattr(pose, 'behind_wall'):
            w, h = pose.size
            u = (box[0] + box[2]) * w / 2
            for dy in (0.0, 0.03, 0.06, 0.09, 0.12, 0.16):
                cand_y1 = min(.992, box[3] + dy)
                hit = pose.floor((u, min(cand_y1 * h, h - 2.5)))
                if hit and not pose.behind_wall(hit[0]):
                    if dy > 0:
                        box[3] = cand_y1
                        vlm['proposal_id'] = 'vlm'
                    break
        contact_xy = None
        if pose and hasattr(pose, 'floor'):
            w, h = pose.size
            hit = pose.floor(((box[0] + box[2]) * w / 2, min(box[3] * h, h - 2.5)))
            if hit:
                contact_xy = hit[0]
        locate_req = {'camera_id': cid, 'frame_id': vlm['frame_id'], 'room_id': vlm['room_id'],
                      'proposal_id': vlm['proposal_id'], 'label': label,
                      'model_checked': True, 'model': vlm.get('model'),
                      **({'contact_xy_m': contact_xy} if contact_xy else {})}
        if vlm['proposal_id'] == 'vlm':
            locate_req['box'] = box
        if vlm.get('resting_on'):
            locate_req['resting_on'] = vlm['resting_on']
            if vlm['resting_on'] in ('furniture', 'wall'):
                # Not on the floor, so the floor point under the box is too far away: widen the pin instead of pretending.
                locate_req['max_height_m'] = self.vlm_raised_max_m
        return locate_req, contact_xy

    def _vlm_groups(self, matches, label, epochs):
        """Confirmed camera matches grouped into distinct physical objects.

        Two matches in one camera are two objects. Matches from different cameras are the same object when their
        map positions agree within the larger of their uncertainties (at most 1 m): it was seen from two angles.
        """
        if len(matches) == 1:
            return [{**matches[0], 'spot': None, 'also_seen_by': []}]
        groups = []
        for match in matches:
            match = dict(match)
            request, _ = self._vlm_locate_request(match, label)
            with self.lock:
                try:
                    spot = self.map_objects.locate(request, epochs[match['camera_id']], save=False)
                except ValueError:
                    spot = None
            item = {**match, 'spot': spot, 'also_seen_by': []}
            for index, other in enumerate(groups):
                if not spot or not other['spot'] or other['camera_id'] == item['camera_id']:
                    continue
                apart = math.hypot(spot['map_position']['x_m'] - other['spot']['map_position']['x_m'],
                                   spot['map_position']['y_m'] - other['spot']['map_position']['y_m'])
                if apart <= min(1., max(spot['uncertainty_m'], other['spot']['uncertainty_m'], .3)):
                    # Keep the view that places it better; name the other camera.
                    better, worse = (item, other) if spot['uncertainty_m'] < other['spot']['uncertainty_m'] else (other, item)
                    better['also_seen_by'] = [*other['also_seen_by'], worse['camera_name']]
                    groups[index] = better
                    break
            else:
                groups.append(item)
        return groups

    def _vlm_ambiguous(self, label, site, seen, groups, cameras, unavailable, include_evidence):
        """Several different things match: offer them, numbered, and remember exactly what was offered."""
        rooms = {cid: camera.get('room_name') for cid, camera in self.registry.cameras.items()}
        frames = {camera['camera_id']: camera for camera in cameras}
        groups = sorted(groups, key=lambda g: (str(g['room_id']), g['camera_name'], g['box'][0]))
        search_id = str(uuid.uuid4())
        offered = []
        for number, group in enumerate(groups, 1):
            spot = group['spot']
            candidate = {'n': number, 'room_id': group['room_id'], 'room_name': rooms.get(group['camera_id']),
                         'camera_id': group['camera_id'], 'camera_name': group['camera_name'], 'bbox_1000': group['bbox_1000'],
                         'in_frame': in_frame(group['box']), 'resting_on': group.get('resting_on'), 'also_seen_by': group['also_seen_by'],
                         'map_position': spot and spot['map_position'], 'uncertainty_m': spot and spot['uncertainty_m']}
            if include_evidence:
                frame = frames[group['camera_id']]
                candidate['evidence'] = {'camera_id': group['camera_id'], 'frame_id': frame['frame_id'],
                                         'source_received_at': frame['source_received_at'], 'image': frame['raw_image']}
            offered.append(candidate)
        with self.lock:
            choices = getattr(self, 'find_choices', None) or {}
            choices[search_id] = {'at': time.time(), 'label': label, 'candidates': [
                {'camera_id': g['camera_id'], 'bbox_1000': g['bbox_1000'], 'resting_on': g.get('resting_on')} for g in groups]}
            self.find_choices = dict(list(choices.items())[-8:])
        return {'schema': 'wendy.go2-vlm-find.v1', 'read_only': True, 'model_checked': True, **{key: site[key] for key in IDENTITY},
                'label': label, 'found': False, 'status': 'ambiguous', 'model': seen.get('model'), 'latency_s': seen.get('latency_s'),
                'cameras_checked': seen.get('cameras_checked', []), 'cameras_unavailable': unavailable,
                'reason': f'{len(offered)} different things match; the user has to choose one',
                'search_id': search_id, 'candidates': offered, 'object': None, 'preview': None,
                'camera_id': None, 'camera_name': None, 'bbox_1000': None, 'box': None, 'proposal_id': None, 'contact_xy_m': None}

    def _vlm_chosen(self, label, choose, cameras):
        """Bind a choice to the candidate that was offered: the same camera and the same place in its picture."""
        if (not isinstance(choose, dict) or set(choose) != {'search_id', 'candidate'} or not isinstance(choose['search_id'], str)
                or isinstance(choose['candidate'], bool) or not isinstance(choose['candidate'], int)):
            raise ValueError('Invalid choice')
        with self.lock:
            offered = (getattr(self, 'find_choices', None) or {}).get(choose['search_id'])
        if not offered or time.time() - offered['at'] > self.find_choice_ttl_s or offered['label'].casefold() != label.casefold() \
                or not 1 <= choose['candidate'] <= len(offered['candidates']):
            raise ValueError('choice_expired_search_again')
        candidate = offered['candidates'][choose['candidate'] - 1]
        camera = next((c for c in cameras if c['camera_id'] == candidate['camera_id']), None)
        checked = [{'camera_id': c['camera_id'], 'camera_name': c['camera_name'], 'room_id': c['room_id']} for c in cameras if c is camera]
        if not camera:
            return {'found': False, 'cameras_checked': checked, 'reason': 'The camera that showed the chosen object has no current frame'}
        result = vlm_recheck(label, camera, candidate['bbox_1000'], candidate.get('resting_on'))
        if not result.get('found'):
            result['reason'] = f"The chosen {label} is no longer where it was offered. " + str(result.get('reason') or '')
        return result

    def vlm_find_route(self, data):
        """Ask the local vision LLM (e.g. qwen3.8-flash-next-iq2_xs) to inspect all calibrated room cameras,
        pin the matched object on the site scan, and optionally preview a route to it. Read-only: never moves Go2."""
        label = str(data.get('label') or '').strip()
        if not 1 <= len(label) <= 80:
            raise ValueError('Invalid object label')
        site = self.selected_site(data)
        epochs = getattr(self, 'camera_scan_epochs', {})
        cameras = []
        # Opt-in (ROOM_FIND_FRAME_WAIT_S, 0-15 s, default 0): a camera on a slow link delivers a frame every several
        # seconds. A find that starts on its old frame can end after that frame's 25 s limit, and then nothing is
        # placed. So first wait, at most this long, until every camera that is alive (a frame in the last 90 s) has
        # one no older than 4 s. Cameras that are down are not waited for. No age limit is changed.
        wait_until = time.time() + getattr(self, 'find_frame_wait_s', 0)
        while time.time() < wait_until:
            with self.lock:
                ages = [time.time() - float((self.registry.frames.get(cid) or {}).get('source_received_at') or 0)
                        for cid in self.active_camera_ids
                        if cid in epochs and self.pose_matches(self.map_objects.calibrations.get(cid), site)
                        and not (data.get('room_id') and self.registry.cameras[cid]['room_id'] != data['room_id'])]
            if not any(4 < age <= 90 for age in ages):
                break
            time.sleep(.25)
        for attempt in range(2):
            with self.lock:
                cameras = []
                unavailable = []
                for cid in sorted(self.active_camera_ids):
                    if (cid not in epochs or not self.pose_matches(self.map_objects.calibrations.get(cid), site)
                            or (data.get('room_id') and self.registry.cameras[cid]['room_id'] != data['room_id'])):
                        continue
                    cam_meta = self.registry.cameras.get(cid, {})
                    # A camera with no current frame is named in the answer: "not seen" never covers its room.
                    unavailable.append({'camera_id': cid, 'camera_name': cam_meta.get('name') or cid, 'room_id': cam_meta.get('room_id')})
                    try:
                        obs = self.registry.get(cid)
                    except (ValueError, KeyError):
                        cand = self.registry.frames.get(cid)
                        if not cand or not (0 <= time.time() - float(cand.get('source_received_at') or 0) <= 25):
                            continue
                        obs = cand
                    raw = self.raw_images.get(cid)
                    if not raw or not raw.get('data_url'):
                        continue
                    unavailable.pop()
                    cameras.append({
                        'camera_id': cid,
                        'camera_name': cam_meta.get('name') or cid,
                        'room_id': obs['room_id'],
                        'frame_id': obs['frame_id'],
                        'image_size': [obs['image']['width'], obs['image']['height']],
                        'raw_data_url': raw['data_url'],
                        'raw_image': dict(raw),
                        'source_received_at': obs['source_received_at'],
                        'objects': obs.get('objects', []),
                    })
            if cameras:
                break
            if attempt == 0:
                time.sleep(0.5)
        unavailable_now = unavailable

        def answer(result):
            return {**result, 'summary': where_summary(label, result, time.time())}
        if data.get('choose') is not None:
            # The user picked one of the candidates offered earlier: look again at exactly that place, nothing else.
            vlm = self._vlm_chosen(label, data['choose'], cameras)
        else:
            seen = vlm_find_all(label, cameras)
            # The one match is in a camera that cannot put it on the map (too far, grazing, behind a wall): the same
            # object may be in plain view of another camera, which the first look passed over. Look once more in the
            # other cameras only; with nothing there, the unplaceable sighting stands as before.
            only = seen.get('matches') or []
            if len(only) == 1 and len(cameras) > 1:
                request, _ = self._vlm_locate_request(only[0], label)
                with self.lock:
                    try:
                        self.map_objects.locate(request, epochs[only[0]['camera_id']], save=False)
                        placeable = True
                    except ValueError:
                        placeable = False
                if not placeable:
                    again = vlm_find_all(label, [camera for camera in cameras if camera['camera_id'] != only[0]['camera_id']])
                    if again.get('matches'):
                        seen = again
            groups = self._vlm_groups(seen.get('matches') or [], label, epochs)
            if len(groups) > 1 and data.get('ask_if_several') is True:
                # A caller that can put the question to a person (chat) gets the candidates; nothing is picked or pinned.
                return answer(self._vlm_ambiguous(label, site, seen, groups, cameras, unavailable_now, data.get('include_evidence') is True))
            # Callers without a way to ask (the map's Find button) keep the clearest match, and are told there were others.
            vlm = {**groups[0], 'other_matches': len(groups) - 1} if groups else {**seen, 'found': False}
        base = {
            'schema': 'wendy.go2-vlm-find.v1', 'read_only': True, 'model_checked': True,
            **{key: site[key] for key in IDENTITY},
            'label': label, 'found': False, 'model': vlm.get('model'), 'latency_s': vlm.get('latency_s'),
            'cameras_checked': vlm.get('cameras_checked', []), 'reason': vlm.get('reason'),
            'camera_id': vlm.get('camera_id'), 'camera_name': vlm.get('camera_name'),
            'bbox_1000': vlm.get('bbox_1000'), 'box': vlm.get('box'),
            'proposal_id': vlm.get('proposal_id'), 'object': None, 'contact_xy_m': None, 'preview': None,
            # For "where is X": found (pinned), seen_not_placed (in view, no map position), not_seen,
            # or ambiguous (several different things match; see candidates).
            'status': 'not_seen', 'confirmed': vlm.get('confirmed'), 'resting_on': vlm.get('resting_on'),
            'rejected': vlm.get('rejected'), 'cameras_unavailable': unavailable_now,
            'room_id': vlm.get('room_id'), 'also_seen_by': vlm.get('also_seen_by') or [], 'other_matches': vlm.get('other_matches', 0),
            'room_name': self.registry.cameras.get(vlm.get('camera_id'), {}).get('room_name'),
        }
        if not vlm.get('found'):
            return answer(base)
        cid = vlm['camera_id']
        locate_req, contact_xy = self._vlm_locate_request(vlm, label)
        with self.lock:
            try:
                pin = self.map_objects.locate(locate_req, epochs[cid], inferred=True)
            except ValueError as problem:
                return answer({**base, 'status': 'seen_not_placed', 'reason': str(problem)})
        base.update(found=True, status='found', reason=vlm.get('reason') or None, object=pin, contact_xy_m=contact_xy)
        base['summary'] = where_summary(label, base, time.time())
        if data.get('include_evidence') is True:
            winner = next(camera for camera in cameras if camera['camera_id'] == cid)
            base['evidence'] = {'camera_id': cid, 'frame_id': winner['frame_id'],
                                'source_received_at': winner['source_received_at'], 'image': winner['raw_image']}
        router = getattr(self, 'site_router', None)
        if (pin.get('location_status') == 'observed' and data.get('site_id') and data.get('model_revision')
                and getattr(self, 'go2_localization', None)
                and router and all(router.identity[key] == site[key] for key in IDENTITY)):
            enabled = bool(getattr(self, 'site_navigation', False))
            try:
                placement, source, doors = self.site_inputs()
            except NavigationRefused as problem:
                return {**base, 'preview_reason': REASONS.get(str(problem), str(problem))}
            with self.site_route_lock:
                if 0 <= pin['uncertainty_m'] <= .25:
                    preview = preview_route(self.site_router, self.site_epochs, placement, source, doors, data,
                                            motion_enabled=enabled, max_route_m=self.site_max_route_m, target=self.pin_target(pin),
                                            legs_per_go=getattr(self, 'site_legs_per_go', 12), max_forward_m=getattr(self, 'max_forward_m', 1.))
                    preview, _ = self._approach(preview, self.pin_target(pin), data, placement, source, doors, enabled)
                else:
                    preview, _ = self._large_vlm_preview(pin, data, placement, source, doors, enabled)
                base['preview'] = preview
        return base

    def object_map(self, data):
        operation = data.get('operation')
        if operation not in ('locate', 'lookup', 'plan', 'clear', 'site_pin'):
            raise ValueError('Unknown object map operation')
        if operation == 'clear':
            # Operator reset: forget every pinned object. Cameras, calibration and Go2's placement are untouched.
            with self.lock:
                return {'schema': 'wendy.map-objects-cleared.v1', 'cleared': self.map_objects.clear()}
        if operation == 'site_pin':
            site = self.selected_site(data)
            cid = data['camera_id']
            with self.lock:
                pose = self.map_objects.calibrations.get(cid)
                if cid not in self.active_camera_ids or not self.pose_matches(pose, site):
                    raise ValueError('site_camera_pose_unavailable')
                self.registry.get(cid)
                return self.map_objects.locate({key: data[key] for key in ('camera_id','frame_id','room_id','proposal_id','label')},
                                               pose.map_epoch)
        if operation in ('locate', 'lookup'):
            epoch = self.site_epoch(data.get('camera_id') if operation == 'locate' else None, data.get('room_id'))
            if epoch is None:
                snapshot = self.read_map()
                if snapshot.get('schema') != 'wendy.go2-map.v1' or not 0 <= snapshot['age_s'] <= .5:
                    raise NavigationRefused('map_stale')
                epoch = snapshot['map_epoch']
            with self.lock:
                if operation == 'lookup':
                    target = self.map_objects.last_known(data['label'], data['room_id'], epoch)
                    return {**target, 'location_status':'last_known'} if target and target['source']['camera_id'] in self.active_camera_ids else {'status':'not_found'}
                if data['camera_id'] not in self.active_camera_ids:raise ValueError('Camera is inactive for this run')
                self.registry.get(data['camera_id'])
                return self.map_objects.locate(data, epoch)
        with self.navigation_lock:
            grid = self.navigation.map()
            with self.lock:
                target = self.map_objects.resolve(data['object_id'], grid.epoch)
                if target['source']['camera_id'] not in self.active_camera_ids:raise ValueError('Target camera is inactive for this run')
            result=self.navigation.object_plan(target, grid)
            self.navigation.plans[result['plan_id']]['mapped_object_id']=target['object_id']
            self.navigation.plans[result['plan_id']]['target_geometry']=self.target_geometry(target)
            return result

    def site_epoch(self, camera_id, room_id):
        """Scan identity for a scan-posed camera, or for a room whose active cameras share one scan."""
        epochs = getattr(self, 'camera_scan_epochs', {})
        if camera_id is not None:
            return epochs.get(camera_id)
        found = {epoch for cid, epoch in epochs.items()
                 if cid in self.active_camera_ids and self.registry.cameras[cid]['room_id'] == room_id}
        return found.pop() if len(found) == 1 else None

    @staticmethod
    def target_geometry(target):
        return {'position':dict(target['map_position']), 'uncertainty_m':target['uncertainty_m'],
                'calibration_id':target['calibration_id']}

    def check_object_route(self, plan):
        target=self.map_objects.resolve(plan['mapped_object_id'],plan['map_epoch'])
        if target['source']['camera_id'] not in self.active_camera_ids:
            raise NavigationRefused('object_camera_inactive')
        if self.target_geometry(target)!=plan['target_geometry']:
            raise NavigationRefused('object_location_changed_replan_required')
        return target

    def cloud(self):
        with self.cloud_lock:
            if self.cloud_cache and time.monotonic()-self.cloud_received_mono<2:return self.cloud_cache
            data=classify_cloud(self.read_map('/mapping/cloud',3000000))
            self.cloud_cache=data;self.cloud_received_mono=time.monotonic()
            return data

    def active_snapshot(self,label=None):
        result=self.registry.snapshot(label)
        result['frames']=[row for row in result['frames'] if row['camera_id'] in self.active_camera_ids]
        result['objects']=[row for row in result['objects'] if row['camera_id'] in self.active_camera_ids]
        result['active_camera_ids']=sorted(self.active_camera_ids)
        return result

    def console_state(self):
        error=None
        # Per-stage times, returned with the state so the map page can show which stage is slow.
        clock=time.monotonic;started=clock();timings={}
        try:
            # The display does not use controller ranges. A second Go2 request
            # here can exhaust the console deadline when Go2 is unreachable.
            view=overview(self.read_map(include_navigation_ranges=False));self.last_console_map=view
        except Exception as problem:
            error=str(problem) if isinstance(problem,NavigationRefused) else 'Map source unavailable'
            view={**self.last_console_map,'stale':True} if self.last_console_map else None
        timings['go2_map']=clock()-started;stage=clock()
        with self.lock:
            registry=self.active_snapshot()
            mapped_objects=[t for t in self.map_objects.known_targets(view['map_epoch']) if t['source']['camera_id'] in self.active_camera_ids] if view and not view['stale'] else []
            # Scan-frame pins never depend on the Go2 map being available.
            site_objects=[t for epoch in sorted(set(getattr(self,'camera_scan_epochs',{}).values())) for t in self.map_objects.known_targets(epoch) if t['source']['camera_id'] in self.active_camera_ids]
        routes={}
        if view and not view['stale']:
            with self.navigation_lock:
                for plan in self.navigation.plans.values():
                    if not plan.get('mapped_object_id') or plan['map_epoch']!=view['map_epoch'] or self.navigation.clock()-plan['created']>120:
                        continue
                    try:
                        with self.lock:self.check_object_route(plan)
                    except ValueError:
                        continue
                    routes[plan['mapped_object_id']]={**plan['route_snapshot'], 'age_s':self.navigation.clock()-plan['route_updated'],
                                                     'status':'arrived_at_viewpoint' if plan.get('arrived') else 'planned'}
        timings['cameras_and_pins']=clock()-stage;stage=clock()
        with self.console_lock:pins=self.placements.load()
        imported_sites=[];import_error=None
        try:
            if getattr(self,'site_preview_dir',None):
                imported_sites=read_previews(self.site_preview_dir)
                display_names=self.config.get('site_display_names',{})
                for site in imported_sites:
                    label=display_names.get(site.get('site_id')) if isinstance(display_names,dict) else None
                    if isinstance(label,str) and 0<len(label.strip())<=80:
                        site['display_name']=label.strip()
        except (ValueError,OSError):import_error='Imported site preview unavailable'
        mounts = site_mounts(getattr(self, 'config', {}).get('site_camera_mounts'), imported_sites)
        timings['scan']=clock()-stage;stage=clock()
        reference_status=None
        if getattr(self,'reference_map',None):
            source=getattr(self,'reference_input',{})
            age=source.get('age_s')
            age=age+time.monotonic()-source['received'] if isinstance(age,(int,float)) else None
            registered=bool(view and not view['stale'] and not error)
            reference_status={**self.reference_map.identity,'geometry_read_only':True,
                              'connected':age is not None and age<=.5,'registered':registered,
                              'source_pose':source.get('pose'),'source_map_epoch':source.get('source_map_epoch'),
                              'age_s':age,'pose':getattr(self,'reference_pose',None) if registered else None,
                              'reason':error or getattr(self,'reference_error',None)}
        localization=None
        if getattr(self,'go2_localization',None):localization=self.go2_localization.status()
        elif getattr(self,'go2_localization_error',None):localization={'schema':'wendy.go2-localization.v1','display_only':True,'navigation_ready':False,'state':'unavailable','reason':self.go2_localization_error}
        timings['localization']=clock()-stage
        cameras=[{**camera, 'active':cid in self.active_camera_ids, 'placement':pins.get(cid),
                            'calibration':self.calibration_status(cid,view['map_epoch'] if view else None),
                            'site_mount':mounts.get(cid)} for cid,camera in self.registry.cameras.items()]
        timings['room_total']=clock()-started
        return {'schema':'wendy.room-console.v1','timings_ms':{k:round(v*1000,1) for k,v in timings.items()},'map':view,'map_error':error,'reference_map':reference_status,'go2_localization':localization,
                'cameras':cameras,
                'frames':registry['frames'],'errors':registry['errors'],'mapped_objects':mapped_objects,'site_objects':site_objects,'object_routes':list(routes.values()),
                'imported_sites':imported_sites,'imported_sites_error':import_error,
                'placement_note':'Operator references only; camera pixels are not calibrated floor coordinates.'}

    def save_placement(self,data):
        view=overview(self.read_map())
        with self.console_lock:return self.placements.save(data,view)

    def calibration_status(self,cid,epoch):
        with self.lock:calibration=self.map_objects.calibrations.get(cid)
        if not calibration:return {'active':False,'reason':'not_calibrated'}
        if isinstance(calibration,SiteCameraPose):
            return {'active':True,'frame':'site','site_id':calibration.site_id,'map_epoch':calibration.map_epoch,
                    'max_error_m':None,'reprojection_rms_px':calibration.pixel_sigma,'calibration_id':calibration.identity,
                    'site_pose':calibration.display_pose(),'reason':None}
        return {'active':calibration.map_epoch==epoch,'map_epoch':calibration.map_epoch,'max_error_m':calibration.error_m,'calibration_id':calibration.identity,'reason':None if calibration.map_epoch==epoch else 'previous_map'}

    def calibrate(self,data):
        operation=data.get('operation')
        snapshot=self.read_map()
        if snapshot.get('schema')!='wendy.go2-map.v1' or not 0<=snapshot['age_s']<=.5:raise ValueError('Fresh map required')
        if operation=='start':
            cid=data['camera_id']
            if cid not in self.active_camera_ids:raise ValueError('Camera is inactive for this run')
            with self.lock:
                observation=self.registry.get(cid);observation['image']=dict(self.raw_images[cid])
            cloud=calibration_cloud(self.cloud(),snapshot)
            with self.calibration_lock:return self.calibration_console.start(cid,observation,cloud)
        if operation=='fit':
            value={k:v for k,v in data.items() if k!='operation'}
            if type(value.get('activate',False)) is not bool:raise ValueError('Invalid activation flag')
            with self.calibration_lock:
                basis=snapshot.get('calibration_basis')
                calibration,stored,report=self.calibration_console.fit(value,snapshot['map_epoch'],basis)
                if value.get('activate') is True:
                    # Re-read the epoch after fitting; map reset cannot activate old geometry.
                    fresh=self.read_map()
                    if (fresh.get('schema')!='wendy.go2-map.v1' or fresh['map_epoch']!=calibration.map_epoch
                            or not 0<=fresh['age_s']<=.5 or fresh.get('calibration_basis')!=basis):
                        raise ValueError('Map or placement changed; calibration not activated')
                    with self.lock:
                        if isinstance(self.map_objects.calibrations.get(calibration.camera_id), SiteCameraPose):
                            raise ValueError('An optical pose is installed for this site. Keep it active and use Fit only to check this floor calibration.')
                    self.calibration_console.persist(stored)
                    with self.lock:
                        self.map_objects.calibrations[calibration.camera_id]=calibration;getattr(self,'camera_scan_epochs',{}).pop(calibration.camera_id,None)
                        self.map_objects.frames=__import__('collections').deque((f for f in self.map_objects.frames if f['camera_id']!=calibration.camera_id),maxlen=256)
                    report['active']=True
                return report
        raise ValueError('Unknown calibration operation')

    def fetch_camera(self, camera, timeout=3):
        cid = camera['id']
        source = camera.get('source', 'native')
        url = self.origins[source]+'/v1/cameras/'+quote(cid)+'/observation'
        req = Request(url, headers={} if source == 'relay' else {'Authorization': 'Bearer '+self.token})
        # Prevent redirects from sending credentials to another origin.
        from urllib.request import HTTPSHandler, HTTPRedirectHandler, ProxyHandler, build_opener
        class NoRedirect(HTTPRedirectHandler):
            def redirect_request(self, *args, **kwargs): return None
        handlers = [NoRedirect]
        if source == 'relay':
            handlers += [ProxyHandler({}), HTTPSHandler(context=self.relay_tls)]
        with build_opener(*handlers).open(req, timeout=timeout) as response:
            raw = response.read(2_100_001)
        if len(raw) > 2_100_000: raise ValueError('Camera response too large')
        return json.loads(raw)

    def video_frame(self, camera):
        data = self.fetch_camera(camera, timeout=.8)
        validate_frame(data, camera, self.tenant, time.time(), self.max_receive_age_ms, decode=False)
        return {'frame_id': data['frame_id'], 'source_received_at': data['received_at'], 'image': data['image']}

    def capture(self, camera):
        cid = camera['id']
        data = self.fetch_camera(camera)
        image = validate_frame(data, camera, self.tenant, time.time(), self.max_receive_age_ms)
        with self.lock:
            previous = self.registry.frames.get(cid)
            if previous and previous['frame_id'] == data['frame_id']:
                raise ValueError('Camera frame not advancing')
        detections, elapsed = self.detector.predict(image)
        if os.environ.get('ROOM_GREEN_PROPOSALS','1')=='1':detections+=green_regions(image)
        value = observation(data, camera, image, detections, self.detector.model_sha256, elapsed)
        pose = self.map_objects.calibrations.get(cid)
        if getattr(pose, 'frame', None) == 'site' and tuple(image.size) == pose.size:
            for proposal in value['objects']:
                hint = pose.floor_hint(proposal['box'])
                if hint: proposal['if_on_floor'] = hint
        with self.lock:
            self.registry.put(value);self.raw_images[cid]=data['image']
            self.map_objects.remember(value)

    def poll(self):
        while not self.stopping.is_set():
            for camera in self.registry.cameras.values():
                if camera['id'] not in self.active_camera_ids:continue
                if self.stopping.is_set(): break
                try: self.capture(camera)
                except Exception as e:
                    # Diagnostic class only: URLs/credentials/raw images never enter logs.
                    with self.lock: self.registry.fail(camera['id'], type(e).__name__)
            self.stopping.wait(self.poll_s)

    def result(self, path, query):
        if path=='/v1/console':return self.console_state()
        if path=='/v1/console/cloud':return self.cloud()
        if path=='/v1/console/g1-pose':
            if not getattr(self, 'g1_localization', None):raise KeyError(path)
            return self.g1_localization.status()
        if path=='/v1/console/g1-pose/observation':
            if not getattr(self, 'g1_localization', None):raise KeyError(path)
            return self.g1_localization.status(passive=True)
        if path=='/v1/console/g1-floor-colors':
            # Read-only: where the G1 may be sent on the survey (green) and the surveyed floor she must avoid (red).
            if not getattr(self, 'g1_localization', None):raise KeyError(path)
            localization=self.g1_localization
            return localization.preview({**localization.engine.identity, 'floor_colors': True})
        if path=='/v1/console/go2-pose':
            if not getattr(self,'go2_localization',None):raise KeyError(path)
            return self.go2_localization.pose_status()
        if path=='/v1/console/walkable-map':
            return self.walkable_map_snapshot()
        if path.startswith('/v1/console/observation/'):
            cid=path.removeprefix('/v1/console/observation/')
            if cid not in self.active_camera_ids:raise ValueError('Camera is inactive for this run')
            with self.lock:
                result=self.registry.get(cid)
                if query.get('raw',['0'])[0]=='1':result['image']=dict(self.raw_images[cid])
            result['receive_age_ms']=round((time.time()-result['source_received_at'])*1000)
            result['annotation_mode']='raw' if query.get('raw',['0'])[0]=='1' else 'YOLO + color attention'
            return result
        with self.lock:
            if path.startswith('/v1/camera-pins/'):
                return self.map_objects.live_site_pins(path.removeprefix('/v1/camera-pins/'), self.active_camera_ids)
            if path == '/health':
                data = self.active_snapshot()
                return {'service': 'room-perception', 'read_only': True,
                        'ready': len(data['frames']) == len(self.active_camera_ids),
                        'current_cameras': len(data['frames']), 'configured_cameras': len(self.active_camera_ids), 'active_camera_ids':sorted(self.active_camera_ids),
                        'errors': data['errors'], 'model_sha256': self.detector.model_sha256}
            if path == '/v1/rooms':
                result = self.active_snapshot(query.get('label', [None])[0])
                result['floor_calibrations'] = {cid: calibration.map_epoch for cid, calibration in self.map_objects.calibrations.items() if cid in self.active_camera_ids}
                result['object_map_rooms'] = sorted({self.registry.cameras[cid]['room_id'] for cid in self.map_objects.calibrations if cid in self.active_camera_ids})
                return result
            if path.startswith('/v1/observations/'):
                cid = path.removeprefix('/v1/observations/')
                if cid not in self.active_camera_ids: raise ValueError('Camera is inactive for this run')
                if cid not in self.registry.cameras: raise KeyError('Unknown camera')
                result = self.registry.get(cid)
                result['receive_age_ms'] = round((time.time()-result['source_received_at'])*1000)
                with self.console_lock:result['camera_placement']=self.placements.load().get(cid)
                return result
        raise KeyError('Unknown route')


def main():
    from g1_site_localization import G1Refusal
    app = RoomService()
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_): pass
        def do_POST(self):
            if not hmac.compare_digest(self.headers.get('Authorization',''),'Bearer '+app.token):
                return self.reply(401,{'error':'unauthorized'})
            try:
                if self.path not in ('/v1/navigation','/v1/placements','/v1/object-map','/v1/calibration','/v1/site-route','/v1/vlm-find','/v1/site-visibility','/v1/g1-recalibrate','/v1/g1-auto-calibrate'):return self.reply(404,{'error':'not_found'})
                length=int(self.headers.get('Content-Length','0'))
                if not 0<length<=(32768 if self.path=='/v1/calibration' else 2048):raise ValueError('Invalid request size')
                data=json.loads(self.rfile.read(length))
                if self.path == '/v1/calibration': result=app.calibrate(data)
                elif self.path == '/v1/object-map': result = app.object_map(data)
                elif self.path == '/v1/placements': result = app.save_placement(data)
                elif self.path == '/v1/site-route': result = app.site_route(data)
                elif self.path == '/v1/vlm-find': result = app.vlm_find_route(data)
                elif self.path == '/v1/site-visibility': result = app.site_visibility(data)
                elif self.path == '/v1/g1-recalibrate':
                    # An operator marks where the G1 stands on the site: the wall fit is then only searched near it.
                    if not getattr(app,'g1_localization',None): raise ValueError('g1_localization_off')
                    try: result = app.g1_localization.recalibrate(data)
                    except G1Refusal as e: return self.reply(409,{'error':str(e),'checks':e.checks})
                elif self.path == '/v1/g1-auto-calibrate':
                    # Operator asks the room cameras to confirm the LiDAR fit now; thresholds are unchanged.
                    if not getattr(app,'g1_localization',None): raise ValueError('g1_localization_off')
                    try: result = app.g1_localization.auto_calibrate(data)
                    except G1Refusal as e: return self.reply(409,{'error':str(e),'checks':e.checks})
                else: result = app.navigate(data['operation'],data)
                return self.reply(200,result)
            except Exception as e:return self.reply(409,{'error':str(e) if isinstance(e,(NavigationRefused,ValueError)) else 'map_planning_unavailable'})
        def reply(self,status,result):
            payload=json.dumps(result,allow_nan=False).encode()
            self.send_response(status);self.send_header('Content-Type','application/json');self.send_header('Cache-Control','no-store');self.send_header('Content-Length',str(len(payload)));self.end_headers();self.wfile.write(payload)
        def do_GET(self):
            status = 200
            if not hmac.compare_digest(self.headers.get('Authorization', ''), 'Bearer '+app.token):
                status, result = 401, {'error': 'unauthorized'}
            else:
                parsed = urlsplit(self.path)
                if parsed.path.startswith('/v1/console/camera-video/'):
                    camera = app.video.get(parsed.path.removeprefix('/v1/console/camera-video/'))
                    if camera is None:
                        return self.reply(404, {'error': 'camera_video_unavailable'})
                    self.send_response(200)
                    self.send_header('Content-Type', 'text/event-stream')
                    self.send_header('Cache-Control', 'no-store')
                    self.end_headers()
                    self.connection.settimeout(5)
                    try:
                        with camera.subscribe() as events:
                            for event in events:
                                self.wfile.write(event)
                    except OSError:
                        pass
                    return
                try: result = app.result(parsed.path, parse_qs(parsed.query))
                except KeyError: status, result = 404, {'error': 'not_found'}
                except ValueError: status, result = 503, {'error': 'no_current_evidence'}
            payload = json.dumps(result, allow_nan=False).encode()
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Cache-Control', 'no-store')
            self.send_header('Content-Length', str(len(payload)))
            self.end_headers(); self.wfile.write(payload)
    server = ThreadingHTTPServer(('127.0.0.1', 18122), Handler)
    thread = threading.Thread(target=app.poll, daemon=True); thread.start()
    if app.g1_localization:
        app.g1_localization.start(app.stopping)
    if app.go2_localization:
        threading.Thread(target=app.go2_localization.run, args=(app.stopping,), daemon=True).start()
        threading.Thread(target=app.go2_localization.run_pose, args=(app.stopping,), daemon=True).start()
    if getattr(app, 'walkable_map', None):
        threading.Thread(target=app.door_poll, daemon=True).start()
    try: server.serve_forever()
    finally: app.stopping.set(); server.server_close()


if __name__ == '__main__': main()
