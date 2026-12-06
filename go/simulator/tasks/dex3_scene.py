"""Episode metrics for the WendyOS CokeScene. The upstream controller owns physics."""

from .wendy_scene import CokeScene as WendyScene


class CokeScene(WendyScene):
    def __init__(self, expert):
        super().__init__(expert)
        # Keep the training camera's resolution and exposure schedule. Shadows and
        # multisampling dominate software rendering in the ARM VM.
        self.model.vis.quality.offsamples = 0
        self.model.vis.quality.shadowsize = 128
        self.model.light_castshadow[:] = False
        self.model.mat_reflectance[:] = 0
        self.hand_geoms = {
            i
            for i in range(self.model.ngeom)
            if "right_hand" in self.model.body(int(self.model.geom_bodyid[i])).name
        }
        if not self.hand_geoms:
            raise ValueError("The scene requires the Dex3 right hand")
        self.held_frames = self.longest_hold = 0

    def reset(self):
        super().reset()
        self.held_frames = self.longest_hold = 0

    def step(self, target_q43=None):
        advanced = super().step(target_q43)
        if advanced:
            touched = set()
            for contact in self.data.contact:
                if contact.dist > 0 or contact.efc_address < 0:
                    continue
                a, b = map(int, contact.geom)
                if self.model.geom_bodyid[a] == self.can:
                    touched.add(b)
                elif self.model.geom_bodyid[b] == self.can:
                    touched.add(a)
            lift = self.data.xpos[self.can, 2] - self.initial_can[2]
            held = lift >= 0.05 and bool(touched) and touched <= self.hand_geoms
            self.held_frames = self.held_frames + 1 if held else 0
            self.longest_hold = max(self.longest_hold, self.held_frames)
        return advanced

    def metrics(self):
        return {
            **super().metrics(),
            "longest_lifted_hand_contact_s": self.longest_hold / 40,
            "pickup_passed": self.longest_hold >= 20,
        }
