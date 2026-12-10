"""Command acceleration follows elapsed physics time at every supported step."""

import unittest

import numpy as np

from g1_sim.simulation import DEFAULT_ASSETS, Simulation


class CommandRampTest(unittest.TestCase):
    def test_acceleration_braking_and_reversal_are_timestep_invariant(self):
        traces = []
        for timestep in (.001, .002, .004):
            with self.subTest(timestep=timestep):
                clock = [0.]
                sim = Simulation(asset_dir=DEFAULT_ASSETS, monotonic=lambda: clock[0])
                sim.model.opt.timestep = timestep
                sim.decimation = round(sim.policy.period / timestep)
                token = sim.arm()
                samples = []
                for command, duration in (((.3, -.25, .2), .08),
                                          ((-.3, .25, -.2), .16),
                                          (None, .08)):
                    if command is None:
                        sim.stop(token)
                    for _ in range(round(duration / timestep)):
                        clock[0] += timestep
                        if command is not None:
                            sim.command_velocity(*command, token=token)
                        sim.step()
                    samples.append(sim.applied_command.copy())
                # 1 m/s² translation and 2 rad/s² yaw, including a reversal and
                # an explicit Stop. The stock 2 ms case keeps its old rates.
                np.testing.assert_allclose(samples, [[.08, -.08, .16],
                                                     [-.08, .08, -.16],
                                                     [0., 0., 0.]], atol=1e-12)
                self.assertAlmostEqual(sim.data.time, .32)
                traces.append(samples)
        if len(traces) == 3:
            np.testing.assert_allclose(traces, np.broadcast_to(traces[1], (3, 3, 3)), atol=1e-12)


if __name__ == "__main__":
    unittest.main()
