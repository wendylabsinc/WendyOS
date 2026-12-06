"""Imported-room Go2 using WendyOS's unchanged MuJoCo model and gait policy."""
import math
import numpy as np
from go2_sim.sensors import instrumented_model
from go2_sim.simulation import DEFAULT_ASSETS, Simulation


class RoomRobot(Simulation):
    def __init__(self, manifest, assets=DEFAULT_ASSETS):
        super().__init__(assets, model=instrumented_model(
            assets, sandbox=False, environment=(manifest, {})))
        self.locomotion_profile = "stock"
        # Shared room bookkeeping. Go2 has no hand or manipulation adapter.
        self.item_ids = {}
        self.fingers = []
        self.hand_q = self.hand_v = np.array([], dtype=int)
        self.finger_target = np.array([])
        self.reach = self.approach = self.hold_target = None

    def set_locomotion_profile(self, name):
        if name != "stock":
            raise ValueError("Go2 uses its pinned stock walking policy")

    def yaw(self):
        w, x, y, z = self.data.qpos[3:7]
        return math.atan2(2*(w*z+x*y), 1-2*(y*y+z*z))

    def snapshot(self):
        return {**super().snapshot(), "robot": "go2", "locomotion_profile": "stock"}
