"""Autonomous sensor mission. Simulator truth is confined to acquisition and evaluation."""
import copy
import hashlib
import json
import math
import struct
import threading
import time
import uuid
import zlib
from urllib.parse import urlparse

import numpy as np

from ground.server import Handler
from recording import Recorder
from .server import AirGroundRuntime
from .flight import FlightClient, FlightCancelled
from .localization import BlueprintLocalizer, wrap
from .perception import estimated_camera_pose, camera_pose_covariance, detect_beacon
from .sensor_camera import SensorRenderer, capture_snapshot, camera_calibration
from .planning import coverage, GroundPlanner


def png(rgb):
    def chunk(name, content):
        return struct.pack('!I',len(content))+name+content+struct.pack('!I',zlib.crc32(name+content)&0xffffffff)
    h,w,_ = rgb.shape
    rows = b''.join(b'\0'+row.tobytes() for row in rgb)
    return b'\x89PNG\r\n\x1a\n'+chunk(b'IHDR',struct.pack('!2I5B',w,h,8,2,0,0,0))+chunk(b'IDAT',zlib.compress(rows))+chunk(b'IEND',b'')


def body_pose(estimate, scan):
    x,y,yaw = estimate['pose']
    roll,pitch = scan['imu']['rpy_rad'][:2]
    cr,sr,cp,sp,cy,sy = math.cos(roll/2),math.sin(roll/2),math.cos(pitch/2),math.sin(pitch/2),math.cos(yaw/2),math.sin(yaw/2)
    quaternion = [cr*cp*cy+sr*sp*sy,sr*cp*cy-cr*sp*sy,cr*sp*cy+sr*cp*sy,cr*cp*sy-sr*sp*cy]
    covariance = np.zeros((6,6))
    covariance[np.ix_([0,1,5],[0,1,5])] = estimate['covariance']
    covariance[2,2] = scan['body_height_variance_m2']
    covariance[3:5,3:5] = np.asarray(scan['imu']['covariance'])[:2,:2]
    return [x,y,scan['body_height_m']],quaternion,covariance


class SensorRuntime(AirGroundRuntime):
    def __init__(self, world, record_dir=None):
        self.blueprint = world.blueprint()
        self.localizer = BlueprintLocalizer(self.blueprint)
        self.planner = GroundPlanner(self.blueprint)
        self.sensor_state = {'ready':False,'poses':{},'observations':{},'error':None}
        self.sensor_images = {}
        self.sensor_scan = None
        self.sensor_thread = None
        self.recorder = Recorder(record_dir) if record_dir else None
        self.sensor_run_id = self.recorder.state['run_id'] if self.recorder else uuid.uuid4().hex
        self.sensor_anchor_unix_ns = time.time_ns()-round(world.data.time*1e9)
        self.sensor_sequence = 0
        self.survey_route = []
        super().__init__(world)

    def start_sensors(self):
        self.sensor_thread = threading.Thread(target=self.sensor_loop,daemon=True)
        self.sensor_thread.start()

    def record(self, kind, payload, stamp, *, blobs=None, truth=False):
        if self.recorder:
            return self.recorder.record(kind,payload,int(stamp['simulation_ns']),int(stamp['epoch']),blobs=blobs,truth=truth)
        return f"volatile/{stamp['epoch']}/{stamp['simulation_ns']}/{kind}"

    def sensor_loop(self):
        try:
            with SensorRenderer(self.world.model) as renderer:
                last = None
                last_tasks = None
                manifest_recorded = False
                while not self.quit.is_set():
                    with self.lock:
                        stamp = (self.world.epoch,round(self.world.data.time*1e9))
                        if last and stamp[0] == last[0] and stamp[1]-last[1] < 200_000_000:
                            snapshot = None
                        else:
                            self.sensor_sequence += 1
                            snapshot = capture_snapshot(self.world.model,self.world.data,epoch=stamp[0],host_unix_ns=time.time_ns(),host_monotonic_ns=time.monotonic_ns(),capture_id=f'{stamp[0]}/{self.sensor_sequence}')
                            scan = self.world.lidar_capture()
                            drone = self.world.drone_estimate()
                            # This record is quarantined from all navigation/detection inputs.
                            truth = self.world.snapshot()
                            truth['target_position'] = self.world.scene_config['target_position']
                            task_state = {'generation':self.generation,'tasks':copy.deepcopy(list(self.tasks.values())[-20:]),'flight_phase':self.flight_phase}
                            last = stamp
                    if snapshot is None:
                        self.quit.wait(.01)
                        continue
                    if not manifest_recorded:
                        self.record('manifest',{'blueprint':self.blueprint,'cameras':renderer.calibrations,'clock':'simulation_ns scoped by run_id and epoch'},snapshot.stamp)
                        manifest_recorded = True
                    task_digest = hashlib.sha256(json.dumps(task_state,sort_keys=True).encode()).hexdigest()
                    if task_digest != last_tasks:
                        self.record('task',task_state,snapshot.stamp)
                        last_tasks = task_digest
                    estimate = self.localizer.estimate(scan)
                    scan_id = self.record('lidar',scan,snapshot.stamp)
                    estimate['input_record_id'] = scan_id
                    poses = {'inspector':estimate,'scout':drone}
                    pose_id = self.record('pose',poses,snapshot.stamp)
                    observations, images = {}, {}
                    for sensor in renderer.specs:
                        frame = renderer.render(snapshot,sensor)
                        image = png(frame.rgb)
                        frame_id = self.record('frame',{'sensor':sensor,'stamp':frame.stamp,'calibration':frame.calibration,
                            'rgb_encoding':'image/png','depth_encoding':'zlib float32 little-endian','depth_shape':list(frame.depth_m.shape)},
                            frame.stamp,blobs={'rgb.png':image,'depth.f32.zlib':zlib.compress(frame.depth_m.astype('<f4').tobytes())})
                        images[sensor] = image
                        if sensor == 'inspector' and not estimate['trusted']:
                            observations[sensor] = {'accepted':False,'reason':estimate['reason'],'stamp':frame.stamp}
                            continue
                        position, quaternion, covariance = (body_pose(estimate,scan) if sensor == 'inspector' else (drone['position'],drone['quaternion_wxyz'],drone['covariance']))
                        transform = estimated_camera_pose(position,quaternion,frame.calibration)
                        rotation = transform[:3,:3] @ np.asarray(frame.calibration['body_from_optical'])[:3,:3].T
                        camera_cov = camera_pose_covariance(covariance,rotation,frame.calibration)
                        detection = detect_beacon(frame,transform,camera_cov,pose_stamp=frame.stamp)
                        if detection['accepted']:
                            detection['observation'].update(frame_record_id=frame_id,pose_record_id=pose_id,
                                calibration_sha256=frame.calibration['sha256'])
                        observations[sensor] = detection
                    self.record('target',observations,snapshot.stamp)
                    self.record('truth',truth,snapshot.stamp,truth=True)
                    # Enforce acquisition/delivery separation even if rendering was fast.
                    while not self.quit.is_set():
                        with self.lock:
                            current = round(self.world.data.time*1e9)
                            same_epoch = self.world.epoch == stamp[0]
                            if not same_epoch or current >= max(scan['release_simulation_ns'],drone['release_simulation_ns']):
                                if same_epoch:
                                    self.sensor_scan = scan
                                    self.sensor_images = images
                                    self.sensor_state = {'ready':estimate['trusted'],'poses':poses,'observations':observations,
                                        'epoch':stamp[0],'simulation_ns':stamp[1],'error':None,
                                        'stamp':dict(snapshot.stamp),'run_id':self.sensor_run_id,
                                        'simulation_anchor_unix_ns':self.sensor_anchor_unix_ns,
                                        'recording':'Wendy Data durable local journal' if self.recorder else 'disabled'}
                                break
                        self.quit.wait(.005)
        except Exception as error:
            with self.lock:
                self.sensor_state.update(ready=False,error=f'{type(error).__name__}: {error}')
                self.error = f'sensor acquisition: {error}'
                self.stop()

    def sensor_ready(self):
        value = self.sensor_state
        return bool(value['ready'] and value.get('epoch') == self.world.epoch and
            0 <= round(self.world.data.time*1e9)-value.get('simulation_ns',-10**10) <= 900_000_000 and not value['error'])

    def start_mission(self):
        with self.lock:
            if not self.sensor_ready():
                raise ValueError('waiting for fresh camera and unambiguous LiDAR localization')
            return super().start_mission()

    def reset(self):
        with self.lock:
            result = super().reset()
            self.sensor_state = {'ready':False,'poses':{},'observations':{},'error':None}
            self.sensor_scan = None
            self.sensor_images = {}
            self.sensor_anchor_unix_ns = time.time_ns()-round(self.world.data.time*1e9)
            return result

    def air_observation(self):
        with self.lock:
            if not self.sensor_ready():
                return None
            pose = self.sensor_state['poses']['scout']
            found = self.sensor_state['observations'].get('scout',{})
            if pose['position'][2] < .6 or not found.get('accepted'):
                return None
            return copy.deepcopy(found)

    def submit(self, robot, payload):
        if robot == 'scout':
            return super().submit(robot,payload)
        with self.lock:
            if robot != 'inspector' or not isinstance(payload,dict) or payload.get('action') != 'investigate':
                raise ValueError('sensor ground agent accepts investigate with observed target region')
            if not self.generation or payload.get('generation') != self.generation:
                raise PermissionError('mission generation expired')
            request_id = payload.get('request_id')
            if not isinstance(request_id,str) or not 1 <= len(request_id) <= 200:
                raise ValueError('stable request_id required')
            digest = hashlib.sha256(json.dumps(payload,sort_keys=True,allow_nan=False).encode()).hexdigest()
            key = robot,request_id
            if key in self.requests:
                old,identity = self.requests[key]
                if old != digest:
                    raise ValueError('request_id changed content')
                return {'task_id':identity}
            if robot in self.active or len(self.tasks) >= 500:
                raise ValueError('inspector busy or history full')
            target,evidence = payload.get('target',{}),payload.get('evidence',{})
            point = [float(target.get(k,math.nan)) for k in ('x','y')]
            if not all(math.isfinite(v) and self.blueprint['bounds'][k][0] <= v <= self.blueprint['bounds'][k][1] for v,k in zip(point,('x','y'))):
                raise ValueError('reported region outside map')
            if evidence.get('epoch') != self.world.epoch or not 0 <= round(self.world.data.time*1e9)-evidence.get('simulation_ns',-10**12) <= 5_000_000_000:
                raise ValueError('stale or wrong-epoch sighting')
            if not evidence.get('frame_record_id') or not evidence.get('pose_record_id'):
                raise ValueError('camera and estimated pose evidence required')
            timeout = float(payload.get('timeout_seconds',120))
            if not math.isfinite(timeout) or not 1 <= timeout <= 180:
                raise ValueError('invalid timeout')
            identity = str(uuid.uuid4())
            self.tasks[identity] = dict(task_id=identity,robot=robot,action='investigate',state='running',
                generation=self.generation,started=time.monotonic(),timeout=timeout,target=point,evidence=evidence,
                route=[],waypoint=0,next_plan=0.,sensors_acquired=False,capture_time_ns=round(self.world.data.time*1e9))
            self.requests[key] = digest,identity
            self.active[robot] = identity
            return {'task_id':identity}

    def control(self):
        identity = self.active.get('inspector')
        if identity is None:
            return
        task = self.tasks[identity]
        if task['generation'] != self.generation:
            self._finish(identity,'cancelled',error='mission revoked')
            return
        if time.monotonic()-task['started'] > task['timeout']:
            self._finish(identity,'failed',error='insufficient evidence within investigation budget')
            return
        if not task['sensors_acquired']:
            evidence = task['evidence']
            if evidence.get('epoch') != self.world.epoch or not 0 <= round(self.world.data.time*1e9)-evidence.get('simulation_ns',-10**12) <= 5_000_000_000:
                self._finish(identity,'failed',error='sighting expired while waiting for fresh ground sensors')
                return
        if not self.sensor_ready():
            self.world.stop('inspector')
            return
        task['sensors_acquired'] = True
        estimate = self.sensor_state['poses']['inspector']
        scan = self.sensor_scan
        pose = np.asarray(estimate['pose'])
        if scan['body_height_m'] < .19 or max(abs(v) for v in scan['imu']['rpy_rad'][:2]) > .8:
            self._finish(identity,'failed',error='measured ground posture invalid')
            return
        delta = np.asarray(task['target'])-pose[:2]
        distance = np.linalg.norm(delta)
        found = self.sensor_state['observations'].get('inspector',{})
        evidence = found.get('observation',{})
        if found.get('accepted') and evidence.get('epoch') == self.world.epoch and evidence.get('simulation_ns',-1) >= task['capture_time_ns'] and distance < 1.65 and np.linalg.norm(np.array(list(found['target'].values()))-task['target']) < .30:
            self._finish(identity,'succeeded',result=copy.deepcopy(found))
            return
        if distance <= 1.2:
            heading = wrap(math.atan2(delta[1],delta[0])-pose[2])
            self.world.command('inspector',0.,0.,float(np.clip(heading*1.8,-.6,.6)))
            return
        if not task['route'] or time.monotonic() >= task['next_plan']:
            try:
                task['route'] = self.planner.route(pose[:2],np.asarray(task['target']),scan,pose)
                task['waypoint'] = 1 if len(task['route']) > 1 else 0
                task['next_plan'] = time.monotonic()+2.
            except ValueError as error:
                self.world.stop('inspector')
                task['waiting_for_clearance'] = str(error)
                return
        while task['waypoint'] < len(task['route'])-1 and np.linalg.norm(np.asarray(task['route'][task['waypoint']])-pose[:2]) < .38:
            task['waypoint'] += 1
        goal = np.asarray(task['route'][task['waypoint']])
        delta = goal-pose[:2]
        heading = wrap(math.atan2(delta[1],delta[0])-pose[2])
        ranges = np.array([np.inf if v is None else v for v in scan['ranges_m']])
        front = np.abs(scan['angles_rad']) < .35
        clearance = float(np.min(ranges[front]))
        observed_front = np.count_nonzero(np.isfinite(ranges[front])) >= max(5,math.ceil(np.count_nonzero(front)*.6))
        vx = min(.5,float(np.linalg.norm(delta))*.9) if abs(heading) < .55 and clearance > .55 and observed_front else 0.
        self.world.command('inspector',vx,0.,float(np.clip(heading*1.8,-.65,.65)))

    def fly(self, generation):
        client = FlightClient(self.world.mavlink.address[1],self.flight_cancel,lambda:self.authority(generation))
        try:
            self.flight_phase = 'acquiring measured home'
            while client.measured is None:
                client.pump()
            home = client.position()
            self.survey_route = coverage(self.blueprint,camera_calibration('scout'),home)
            altitude = self.survey_route[0][2]
            self.flight_phase = 'taking off'
            client.takeoff(altitude)
            self.flight_phase = 'camera coverage survey'
            found = self.air_observation()
            for point in self.survey_route:
                if found:
                    break
                found = client.goto(point,self.air_observation)
            if found is None:
                raise RuntimeError('insufficient evidence: coverage completed without a marked target')
            with self.lock:
                self.authority(generation)
                self.detection = found
                self.finish_air(self.flight_task,'succeeded',result=found)
                self.flight_phase = 'camera sighting shared'
            while not self.land_requested.is_set():
                client.pump()
            self.flight_phase = 'returning to measured home'
            client.goto([float(home[0]),float(home[1]),altitude])
            self.flight_phase = 'landing'
            position = client.land()
            with self.lock:
                self.landing_report = {'landed':True,'position':position.tolist(),'simulation_ns':round(self.world.data.time*1e9),
                    'epoch':self.world.epoch,'transport':'MAVLink 2 UDP measured GNSS/IMU','acknowledged':True,'commands':client.commands}
                self.finish_air(self.land_task,'succeeded',result=self.landing_report)
                self.flight_phase = 'landed'
        except Exception as error:
            self.flight_error = str(error)
            status = 'cancelled' if isinstance(error,FlightCancelled) else 'failed'
            self.finish_air(self.flight_task,status,error=str(error))
            self.finish_air(self.land_task,status,error=str(error))
            if client.armed_requested:
                self.flight_phase = 'landing after stop' if status == 'cancelled' else 'landing after fault'
                try:
                    position = client.land()
                    with self.lock:
                        self.landing_report = {'landed':True,'position':position.tolist(),'epoch':self.world.epoch,
                            'simulation_ns':round(self.world.data.time*1e9),'acknowledged':True,'cleanup':True}
                        self.flight_phase = 'landed'
                except Exception as cleanup_error:
                    self.flight_error += f'; landing confirmation failed: {cleanup_error}'
        finally:
            client.close()

    def snapshot(self):
        with self.lock:
            result = super().snapshot()
            result.update(sensor_mode=True,sensors=copy.deepcopy(self.sensor_state),survey_route=copy.deepcopy(self.survey_route),
                localization='LiDAR/static blueprint ground estimate; noisy GNSS/IMU air estimate. Scene poses are evaluation truth only.')
            result['sensors']['ready'] = self.sensor_ready()
            return result


class SensorHandler(Handler):
    def do_GET(self):
        path = urlparse(self.path).path
        runtime = self.server.runtime
        if path == '/api/tools':
            return self.send({'schema':'wendy.sensor-tools.v1','cameras':[{'id':k,'frame_url':f'/api/cameras/{k}/frame.png',
                'calibration_url':f'/api/cameras/{k}/calibration'} for k in ('scout','inspector')],
                'pose_url':'/api/pose','map_url':'/api/map','observations_url':'/api/sensors'})
        if path == '/api/map':
            return self.send(runtime.blueprint)
        if path in ('/api/pose','/api/sensors'):
            with runtime.lock:
                value = copy.deepcopy(runtime.sensor_state)
                value['ready'] = runtime.sensor_ready()
                if path == '/api/pose':
                    estimate = value['poses'].get('inspector',{})
                    pose = estimate.get('pose')
                    value = {'ready':value['ready'],'pose':dict(zip(('x','y','yaw'),pose),covariance=estimate['covariance']) if pose and value['ready'] else None,
                        'acquisition':{'clock':'simulation_ns','epoch':value.get('epoch'),'simulation_ns':value.get('simulation_ns')},
                        'reason':estimate.get('reason',value['error']),'poses':value['poses']}
            return self.send(value)
        parts = path.split('/')
        if len(parts) == 5 and parts[1:3] == ['api','cameras'] and parts[3] in ('scout','inspector'):
            sensor = parts[3]
            if parts[4] == 'calibration':
                return self.send(camera_calibration(sensor))
            if parts[4] == 'frame.png':
                with runtime.lock:
                    raw = runtime.sensor_images.get(sensor)
                    stamp = runtime.sensor_state.get('simulation_ns')
                    epoch = runtime.sensor_state.get('epoch')
                if raw is None:
                    return self.send({'error':'camera not ready'},503)
                self.send_response(200)
                self.send_header('Content-Type','image/png')
                self.send_header('Content-Length',str(len(raw)))
                self.send_header('Cache-Control','no-store')
                self.send_header('X-Simulation-NS',str(stamp))
                self.send_header('X-Simulation-Epoch',str(epoch))
                self.end_headers()
                self.wfile.write(raw)
                return
        return super().do_GET()
