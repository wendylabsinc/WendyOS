"""Planning needs no world poses; unknown range returns never authorize motion."""
import math
import threading
import time
from types import SimpleNamespace
import numpy as np
from air_ground.planning import coverage
from air_ground.sensor_camera import camera_calibration
from air_ground.sensor_runtime import SensorRuntime


def test_coverage_moves_with_map_and_home_without_target_input():
    blueprint={'bounds':{'x':[-3.,3.],'y':[-2.,2.]},'objects':[]}
    route=np.array(coverage(blueprint,camera_calibration('scout'),[-2.,-1.,0.]))
    shifted={'bounds':{'x':[7.,13.],'y':[18.,22.]},'objects':[]}
    other=np.array(coverage(shifted,camera_calibration('scout'),[8.,19.,0.]))
    assert np.allclose(other[:,:2]-route[:,:2],[10.,20.])
    assert len(set(route[:,1])) > 1
    assert route[:,0].min()<0<route[:,0].max()


def test_sensor_control_never_uses_truth_and_unknown_front_stops():
    runtime=SensorRuntime.__new__(SensorRuntime)
    runtime.lock=threading.RLock()
    runtime.generation='g'
    runtime.tasks={'task':{'generation':'g','started':time.monotonic(),'timeout':30,'target':[2.,0.],
        'sensors_acquired':True,'capture_time_ns':1,'route':[[0.,0.],[1.,0.]],'waypoint':1,'next_plan':math.inf}}
    runtime.active={'inspector':'task'}
    commands=[]
    runtime.world=SimpleNamespace(epoch=0,data=SimpleNamespace(time=.2),command=lambda *v:commands.append(v),stop=lambda *v:None)
    runtime.sensor_state={'ready':True,'epoch':0,'simulation_ns':200000000,'error':None,
        'poses':{'inspector':{'pose':[0.,0.,0.]}},'observations':{}}
    angles=np.linspace(-math.pi,math.pi,360,endpoint=False)
    ranges=[None if abs(a)<.35 else 4. for a in angles]
    runtime.sensor_scan={'body_height_m':.3,'imu':{'rpy_rad':[0.,0.,0.]},'angles_rad':angles.tolist(),'ranges_m':ranges}
    runtime.control()
    assert commands[-1][1] == 0.
    runtime.sensor_scan['ranges_m']=[4.]*360
    runtime.control()
    assert commands[-1][1] > 0.


def test_pre_task_ground_image_cannot_confirm_new_investigation():
    runtime=SensorRuntime.__new__(SensorRuntime)
    runtime.generation='g'
    runtime.tasks={'task':{'generation':'g','started':time.monotonic(),'timeout':30,'target':[1.,0.],
        'sensors_acquired':True,'capture_time_ns':100,'route':[]}}
    runtime.active={'inspector':'task'}
    runtime.world=SimpleNamespace(epoch=0,data=SimpleNamespace(time=.2),command=lambda *v:None,stop=lambda *v:None)
    runtime.sensor_scan={'body_height_m':.3,'imu':{'rpy_rad':[0.,0.,0.]}}
    runtime.sensor_state={'ready':True,'epoch':0,'simulation_ns':200000000,'error':None,
        'poses':{'inspector':{'pose':[0.,0.,0.]}},'observations':{'inspector':{'accepted':True,'target':{'x':1.,'y':0.},'observation':{'epoch':0,'simulation_ns':99}}}}
    completed=[]
    runtime._finish=lambda *a,**k:completed.append(a)
    runtime.control()
    assert not completed
    runtime.sensor_state['observations']['inspector']['observation']['simulation_ns']=100
    runtime.control()
    assert completed[0][1]=='succeeded'


def waiting_runtime():
    runtime=SensorRuntime.__new__(SensorRuntime)
    runtime.lock=threading.RLock()
    runtime.generation='g'
    runtime.tasks,runtime.requests,runtime.active={},{},{}
    runtime.blueprint={'bounds':{'x':[-4.,4.],'y':[-4.,4.]}}
    commands=[]
    runtime.world=SimpleNamespace(epoch=2,data=SimpleNamespace(time=.2),
        command=lambda *v:commands.append(v),stop=lambda *v:commands.append(('stop',)))
    runtime.sensor_state={'ready':False,'epoch':2,'simulation_ns':200000000,'error':None,
        'poses':{'inspector':{'pose':[0.,0.,0.]}},'observations':{}}
    runtime.sensor_scan={'body_height_m':.3,'imu':{'rpy_rad':[0.,0.,0.]}}
    payload={'action':'investigate','generation':'g','request_id':'request','target':{'x':1.,'y':0.},
        'evidence':{'epoch':2,'simulation_ns':100000000,'frame_record_id':'frame','pose_record_id':'pose'}}
    identity=runtime.submit('inspector',payload)['task_id']
    outcomes=[]
    runtime._finish=lambda *a,**k:outcomes.append((a,k))
    return runtime,identity,commands,outcomes


def test_handoff_waits_stopped_then_recovers_fresh_sensors():
    runtime,identity,commands,outcomes=waiting_runtime()
    runtime.control()
    assert commands==[('stop',)] and not outcomes
    assert not runtime.tasks[identity]['sensors_acquired']
    runtime.sensor_state['ready']=True
    runtime.control()
    assert runtime.tasks[identity]['sensors_acquired']
    assert commands[-1][0]=='inspector' and not outcomes


def test_waiting_handoff_preserves_original_expiry_and_stop_generation():
    runtime,identity,commands,outcomes=waiting_runtime()
    runtime.world.data.time=5.2
    runtime.sensor_state.update(ready=True,simulation_ns=5200000000)
    runtime.control()
    assert outcomes[0][0]==(identity,'failed') and not commands
    runtime,identity,commands,outcomes=waiting_runtime()
    runtime.generation='revoked'
    runtime.sensor_state['ready']=True
    runtime.control()
    assert outcomes[0][0]==(identity,'cancelled') and not commands
