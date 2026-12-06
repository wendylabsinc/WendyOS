import base64,hashlib,math,sys,uuid,unittest
from pathlib import Path
import numpy as np
sys.path.insert(0,str(Path(__file__).resolve().parents[1]))
from navigation import MapGrid,Navigator,NavigationRefused

def snapshot():
 grid=np.zeros((320,320),dtype=np.uint8);grid[110:210,110:210]=1
 raw=grid.tobytes();return {'schema':'wendy.go2-map.v1','map_epoch':str(uuid.uuid4()),'scan_id':10,'age_s':.1,'slam_health':{'confidence':1,'consecutive_rejects':0},'explorer':{'running':False,'dry_run':True,'state':'idle','goal':None,'path':[]},'pose':{'x':0.,'y':0.,'yaw_rad':0.},'grid':{'width':320,'height':320,'encoding':'base64-uint8-x-major','resolution_m':.1,'origin_xy_m':[-16.,-16.],'data':base64.b64encode(raw).decode(),'sha256':hashlib.sha256(raw).hexdigest()}}

class NavigationTests(unittest.TestCase):
 def test_stale_bad_hash_or_owner_rejected(self):
  for change in ['stale','hash','owner','pose']:
   data=snapshot()
   if change=='stale':data['age_s']=.6
   if change=='hash':data['grid']['sha256']='bad'
   if change=='owner':data['explorer']['running']=True
   if change=='pose':data['pose']['yaw_rad']=float('nan')
   with self.subTest(change=change),self.assertRaises(NavigationRefused):MapGrid(data)
 def test_goal_unknown_and_corner_cut_are_refused(self):
  grid=MapGrid(snapshot())
  with self.assertRaises(NavigationRefused):grid.route((0,0))
  grid.blocked[:]=True;grid.blocked[160,160]=False;grid.blocked[161,161]=False
  with self.assertRaises(NavigationRefused):grid.route((161,161))
 def test_offered_route_forward_and_reset_invalidates(self):
  data=snapshot();rooms={'_current_room':'room-1','_current_map_epoch':data['map_epoch']}
  nav=Navigator(lambda:data,rooms);offered=nav.options('room-1')
  self.assertEqual(len(offered['options']),8)
  step=nav.plan('v0',data['map_epoch'],'room-1',offered['offer_id'])
  self.assertEqual(step['offered_action'],{'action':'forward','amount':1.})   # 1.25 m of clear straight leaves 0.25 m
  data['map_epoch']=str(uuid.uuid4())
  with self.assertRaises(NavigationRefused):nav.progress(step['plan_id'])
  with self.assertRaisesRegex(NavigationRefused,'binding_missing'):nav.options('room-1')
 def test_pose_change_since_offer_blocks_and_room2_needs_anchor(self):
  data=snapshot();nav=Navigator(lambda:data,{'_current_room':'room-1','_current_map_epoch':data['map_epoch']})
  offered=nav.options('room-1');data['pose']['x']=.2
  with self.assertRaisesRegex(NavigationRefused,'pose_changed'):nav.plan('v0',data['map_epoch'],'room-1',offered['offer_id'])
  self.assertEqual(nav.options('room-2')['options'],[])
 def test_only_current_forward_corridor_is_accepted(self):
  data=snapshot();grid=MapGrid(data);end=[.5,0]
  self.assertTrue(grid.line([0,0],end));grid.blocked[164,160]=True
  self.assertFalse(grid.line([0,0],end))
 def test_tight_start_backs_out_without_spinning_and_hands_off_to_normal_route(self):
  data=snapshot()
  raw=bytearray(__import__('base64').b64decode(data['grid']['data']))
  # Place a wall 0.40m in front of Go2 (+x = 0.40m, cell x=164) while behind (-x) is open floor.
  for y in range(150,171):raw[164*320+y]=2
  data['grid']['data']=__import__('base64').b64encode(raw).decode()
  data['grid']['sha256']=__import__('hashlib').sha256(raw).hexdigest()
  nav=Navigator(lambda:data,{})
  grid=nav.map()
  self.assertTrue(grid.needs_escape)
  plan=nav.point_plan([-1.5,0.],grid)
  step=nav.progress(plan['plan_id'])
  self.assertEqual(step['offered_action'],{'action':'backward','amount':.25})
  # Once backed out past 0.55m clearance, normal routing takes over (turns around to walk forward).
  data['pose']['x']=-.5
  step2=nav.progress(plan['plan_id'])
  self.assertIn(step2['offered_action']['action'],('rotate_left','rotate_right'))
 def test_object_route_accepts_aisle_clearance_at_the_start(self):
  data = snapshot()
  raw = bytearray(base64.b64decode(data['grid']['data']))
  raw[160 * 320 + 164] = 2  # Obstacle 0.4 m left of the start.
  data['grid'].update(data=base64.b64encode(raw).decode(), sha256=hashlib.sha256(raw).hexdigest())
  data['site_route'] = {'allow_unseen_global': True}
  nav = Navigator(lambda: data, {})
  grid = nav.map()
  self.assertFalse(grid.free(grid.start))
  self.assertTrue(grid.live_step_free(grid.start))

  target = {'object_id': 'apple', 'label': 'green apple', 'xy_m': [2.17, 0.],
            'uncertainty_m': .12, 'keep_clear_m': .15}
  plan = nav.point_plan([.97, 0.], grid, target=target)
  self.assertEqual(plan['object_id'], 'apple')
  self.assertFalse(nav.progress(plan['plan_id'])['arrived'])

 def test_grazing_forward_corridor_sidesteps_or_turns_instead_of_aborting(self):
  import math
  data=snapshot()
  raw=bytearray(__import__('base64').b64decode(data['grid']['data']))
  # Obstacle just to the right of forward so straight-ahead 0.50m grazes its 0.55m inflation while left is clear
  raw[164*320+154]=2
  data['grid']['data']=__import__('base64').b64encode(raw).decode()
  data['grid']['sha256']=__import__('hashlib').sha256(raw).hexdigest()
  data['pose']['yaw_rad']=math.radians(-10)
  nav=Navigator(lambda:data,{})
  grid=nav.map()
  plan=nav.point_plan([1.5,0.],grid)
  step=nav.progress(plan['plan_id'])
  self.assertIn(step['offered_action']['action'],('left','rotate_left'))

 def test_open_floor_route_with_the_reported_flank_reaches_the_controller(self):
  data = snapshot()
  cells = np.zeros((320,320), dtype=np.uint8)
  cells[80:240,80:240] = 1
  raw = cells.tobytes()
  data['grid'].update(data=base64.b64encode(raw).decode(), sha256=hashlib.sha256(raw).hexdigest())
  data['site_route'] = {'allow_unseen_global': True}
  data['pose'] = {'x':4.027, 'y':-.962, 'yaw_rad':1.283}
  data['explorer'].update(min_left_dist_m=.18, min_right_dist_m=2.01,
                          min_corridor_front_m=.46, min_rear_dist_m=2.03)
  nav = Navigator(lambda: data, {}, turn_and_go=True)
  plan = nav.point_plan([4.85,-1.25], nav.map())
  action = nav.progress(plan['plan_id'])['offered_action']
  self.assertEqual(action, {'action':'right','amount':.25})

 def test_real_doorway_commands_still_refuse_a_short_flank(self):
  data = snapshot()
  data['site_route'] = {'allow_unseen_global': True}
  data['explorer'].update(min_left_dist_m=.18, min_right_dist_m=2.01)
  nav = Navigator(lambda: data, {})
  grid = nav.map()
  plan = {'id':'route', 'goal':[1.,0.], 'qualified':False}
  for action in ({'action':'forward_doorway','amount':.25,'door':'Door2'},
                 {'action':'align_right','amount':10,'door':'Door2'},
                 {'action':'nudge_right','amount':.1}):
   with self.subTest(action=action), self.assertRaisesRegex(NavigationRefused, 'doorway_flank_too_close'):
    nav.step(grid, plan, action, 1., [[0.,0.],[1.,0.]])

class HeadingTests(unittest.TestCase):
 def test_minimum_turn_reversal_band_can_advance_only_on_clear_actual_heading(self):
  import math
  data=snapshot();nav=Navigator(lambda:data,{'_current_room':'room-1','_current_map_epoch':data['map_epoch']})
  offered=nav.options('room-1');step=nav.plan('v0',data['map_epoch'],'room-1',offered['offer_id']);pid=step['plan_id']
  for error in [-17.664,15.196]:
   data['pose']['yaw_rad']=math.atan2(.05,.55)-math.radians(error)
   self.assertEqual(nav.progress(pid)['offered_action']['action'],'forward')
  raw=bytearray(__import__('base64').b64decode(data['grid']['data']));raw[166*320+160]=2
  data['grid']['data']=__import__('base64').b64encode(raw).decode();data['grid']['sha256']=__import__('hashlib').sha256(raw).hexdigest()
  self.assertNotEqual(nav.progress(pid)['offered_action']['action'],'forward')

if __name__=='__main__':unittest.main()


class ForwardLengthTests(unittest.TestCase):
 """Go2 at the origin of a 10 m square of seen, clear floor, facing +X, unless a test says otherwise."""
 def world(self,obstacles=(),free=(110,210,110,210),pose=(0.,0.,0.),doors=None):
  grid=np.zeros((320,320),dtype=np.uint8);grid[free[0]:free[1],free[2]:free[3]]=1
  for x,y in obstacles:grid[int((x+16)/.1),int((y+16)/.1)]=2
  raw=grid.tobytes();data=snapshot()
  data['grid']={**data['grid'],'data':base64.b64encode(raw).decode(),'sha256':hashlib.sha256(raw).hexdigest()}
  data['pose']={'x':pose[0],'y':pose[1],'yaw_rad':pose[2]}
  if doors is not None:data['site_route']={'allow_unseen_global':True,'passable_doors':doors}
  return data
 def first(self,data,goal,**options):
  nav=Navigator(lambda:data,{},**options)
  plan=nav.point_plan(goal,nav.map(),max_route_m=10.)
  return nav,plan,nav.progress(plan['plan_id'])['offered_action']
 def test_long_clear_straight_gives_a_metre_then_shorter_steps_that_never_reach_past_the_goal(self):
  data=self.world()
  nav,plan,action=self.first(data,[3.,0.])
  self.assertEqual(action,{'action':'forward','amount':1.})
  # Walk it with exact nominal progress. Each longer leg leaves the full stopping margin.
  asked=[]
  for _ in range(20):
   step=nav.progress(plan['plan_id'])
   if step.get('arrived'):break
   self.assertEqual(step['offered_action']['action'],'forward')
   amount=step['offered_action']['amount'];asked.append(amount)
   remaining=math.dist([data['pose']['x'],data['pose']['y']],plan['goal_xy_m'])
   self.assertLessEqual(amount,max(.25,remaining-.25)+1e-9)
   data['pose']['x']+=amount
  self.assertEqual(asked[:2],[1.,1.]);self.assertTrue(all(a==.25 for a in asked[3:]),asked)
  self.assertLessEqual(data['pose']['x'],3.+1e-9)                 # never past the goal
  self.assertLessEqual(len(asked),6)                              # was 11 quarter-metre legs
 def test_obstacle_beside_the_line_ahead_shortens_the_step_to_what_is_fully_clear(self):
  # A post 0.5 m to the side, 1.05 m ahead: full clearance holds to 0.75 m, so a 0.5 m step (plus overshoot room) is the longest.
  _,_,action=self.first(self.world(obstacles=[(1.05,.55)]),[3.,-.3])
  self.assertEqual(action['action'],'forward')
  self.assertEqual(action['amount'],.5)
 def test_a_turn_ahead_ends_the_step_before_it(self):
  data=self.world();nav=Navigator(lambda:data,{})
  grid=nav.map();plan={'goal':[.6,2.]}
  straight=[[.05*i,0.] for i in range(13)]+[[.6,.05*i] for i in range(1,40)]       # ahead 0.6 m, then left
  self.assertEqual(nav.forward_length(grid,plan,[0.,0.],straight,3.),.5)
  self.assertEqual(nav.forward_length(grid,plan,[0.,0.],[[.05*i,0.] for i in range(80)],4.),1.)
  self.assertEqual(nav.forward_length(grid,plan,[0.,0.],[[.05*i,0.] for i in range(8)]+[[.4,.05*i] for i in range(1,40)],3.),.25)
 def test_long_legs_fit_only_with_the_full_stopping_margin(self):
  nav=Navigator(lambda:self.world(),{})
  grid=nav.map()
  for distance,expected in ((1.25,1.),(1.24,.75),(1.10,.75),(1.,.75),(.99,.5),(.75,.5),(.74,.25),(.35,.25)):
   with self.subTest(distance=distance):
    points=[[0.,0.],[distance,0.]]
    self.assertEqual(nav.forward_length(grid,{'goal':points[-1]},points[0],points,distance),expected)
 def test_clear_apple_route_uses_one_short_leg_after_a_three_quarter_metre_leg(self):
  data=self.world(pose=(.05,.05,0.))
  nav=Navigator(lambda:data,{})
  target={'object_id':'apple','label':'green apple','xy_m':[1.45,.05],
          'uncertainty_m':.12,'keep_clear_m':.15}
  plan=nav.point_plan([1.14,.05],nav.map(),target=target)
  for amount in (.75,.25):
   step=nav.progress(plan['plan_id'])
   self.assertEqual(step['offered_action'],{'action':'forward','amount':amount})
   data['pose']['x']+=amount
  self.assertTrue(nav.progress(plan['plan_id'])['arrived'])
 def test_tight_clearance_and_doorways_stay_a_quarter_metre(self):
  # A corridor with its walls half a metre either side: clear at the 0.35 m aisle tier only, never at the full 0.55 m.
  walls=[(x/10,y) for x in range(-10,45) for y in (-.5,.5)]
  _,_,action=self.first(self.world(obstacles=walls,doors=[]),[3.,0.])
  self.assertEqual(action,{'action':'forward','amount':.25})
  # Open floor, but a doorway lies across the line 0.9 m ahead.
  _,_,action=self.first(self.world(doors=[[[.9,-.5],[.9,.5]]]),[3.,0.])
  self.assertEqual(action,{'action':'forward','amount':.25})
  _,_,far=self.first(self.world(doors=[[[4.,-.5],[4.,.5]]]),[3.,0.])
  self.assertEqual(far['amount'],1.)
 def test_the_maximum_is_a_setting(self):
  self.assertEqual(self.first(self.world(),[3.,0.],max_forward_m=.5)[2],{'action':'forward','amount':.5})
  self.assertEqual(self.first(self.world(),[3.,0.],max_forward_m=.25)[2],{'action':'forward','amount':.25})
  self.assertEqual(self.first(self.world(),[3.,0.],max_forward_m=.9)[2],{'action':'forward','amount':.75})
  for bad in (0.,.2,1.5,float('nan')):
   with self.assertRaises(ValueError):Navigator(lambda:None,{},max_forward_m=bad)
 def test_route_preview_counts_legs_with_the_longer_steps(self):
  from site_route import estimated_legs
  straight=[[.1*i,0.] for i in range(31)]                                   # 3 m dead ahead
  self.assertEqual(estimated_legs(straight,0.,1.),4)                          # three longer legs and one quarter step
  self.assertEqual(estimated_legs(straight,0.,.25),12)
  self.assertEqual(estimated_legs(straight,math.pi/2,1.),5)                   # one turn first
  bend=[[.1*i,0.] for i in range(21)]+[[2.,.1*i] for i in range(1,21)]       # 2 m, left turn, 2 m
  self.assertEqual(estimated_legs(bend,0.,1.),2+1+3)
