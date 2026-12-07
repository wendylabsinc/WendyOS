import unittest

from house.world import World


class WorldTests(unittest.TestCase):
    def setUp(self):
        self.world = World()
        self.generation = self.world.start()["generation"]

    def skill(self, robot, action, target, request):
        self.world.submit(robot, action, target, request, self.generation)
        for _ in range(4501):
            self.world.step()
            task = self.world.tasks[request]
            if task["state"] != "running":
                self.assertEqual(task["state"], "completed", task)
                return task
        self.fail("skill did not finish")

    def test_delivery_and_delegated_cleaning(self):
        self.skill("helper", "navigate", "kitchen_pickup", "pickup-route")
        self.skill("helper", "pick", "cup", "pick")
        self.skill("helper", "navigate", "living_room_dropoff", "delivery-route")
        self.skill("helper", "place", "living_room_dropoff", "place")
        self.skill("vacuum", "clean", "kitchen", "clean")
        self.assertEqual(self.world.cup, {"location": "living_room_dropoff", "held_by": None})
        self.assertEqual(self.world.dirt["kitchen"], 0)
        self.assertTrue(all(abs(v) < .1 for v in self.world.data.qvel))

    def test_stop_revokes_delayed_commands_and_reset_does_not_restart(self):
        self.world.submit("helper", "navigate", "kitchen", "before-stop", self.generation)
        self.world.step()
        self.world.stop()
        with self.assertRaisesRegex(ValueError, "revoked"):
            self.world.submit("helper", "navigate", "kitchen", "after-stop", self.generation)
        self.assertEqual(self.world.tasks["before-stop"]["state"], "canceled")
        self.world.reset()
        self.assertFalse(self.world.enabled)

    def test_skill_checks_and_idempotency(self):
        with self.assertRaisesRegex(ValueError, "does not have"):
            self.world.submit("vacuum", "pick", "cup", "bad", self.generation)
        with self.assertRaisesRegex(ValueError, "navigate to the cup"):
            self.world.submit("helper", "pick", "cup", "far", self.generation)
        first = self.world.submit("helper", "navigate", "kitchen", "same", self.generation)
        self.assertEqual(first, self.world.submit("helper", "navigate", "kitchen", "same", self.generation))
        with self.assertRaisesRegex(ValueError, "different command"):
            self.world.submit("helper", "navigate", "bedroom", "same", self.generation)

    def test_appliance_outcome_and_finite_limits(self):
        for value in (float("nan"), 17, 31, True):
            with self.assertRaises(ValueError):
                self.world.appliance("air_conditioner", {"target_c": value}, self.generation)
        self.world.appliance("air_conditioner", {"on": True, "target_c": 22.}, self.generation)
        for _ in range(3000):
            self.world.step()
        self.assertLess(self.world.temperature, 22.1)
        self.assertLess(self.world.load(), self.world.solar_watts)


if __name__ == "__main__":
    unittest.main()
