# Unitree room models

The digital twin ships these GLBs with its pose readings. Both use metres, +Y up, +X forward and
the tracking origin at floor level. They retain the original compressed visual meshes and
per-geom colours from [Unitree MuJoCo](https://github.com/unitreerobotics/unitree_mujoco/tree/1eb6642e3f3fdfb7fb13a9794fd6a2dd93ea0e7d/unitree_robots).
The BSD 3-Clause notice is in [LICENSE.txt](LICENSE.txt).

MuJoCo 4.2 applied each visual geom's world transform, trimesh 5.2.5 merged vertices and
smoothed normals at 35 degrees and glTF-Transform 4.5.1 compressed the meshes with Draco.
The GLBs omit export bookkeeping and collision geometry. Nested transform nodes follow
the joint pivots and axes in the MJCF. Each joint's `extras.wendyJoint` records its
LowState motor index, local axis and resting angle in radians.

* `g1.glb` uses `g1/g1_29dof.xml` and its STL files (370,714 triangles, 1.32 m high).
  The zero-angle visuals are reparented to 29 pivots. Motors 0 through 11 are the left
  and right legs, 12 through 14 are the waist and 15 through 28 are the left and right
  arms. The default transform bends the elbows and lowers the arms.
* `go2.glb` uses `go2/go2.xml` and its OBJ meshes (396,942 triangles, 0.70 m long).
  The visuals start in the home keyframe. Each leg starts at 0, 0.9 and -1.8 radians.
  Indices follow the motor order FR, FL, RR, RL with hip, thigh and calf in each leg.
