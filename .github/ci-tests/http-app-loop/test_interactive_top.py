"""Offline screen controls for device top using the dashboard terminal's parser."""
from pathlib import Path
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
try:
    import pyte
except ImportError:
    raise unittest.SkipTest("interactive top controls require the qualified dashboard Python")
from interactive_top import meters, ports, record_visible, require_recovery, stopping_from_service, table


APP = "e2e-00000000-0000-4000-8000-000000000001"
PEER = "e2e-00000000-0000-4000-8000-000000000002"
GROUP = APP + " [group]"
ORDER = [GROUP, "↳ sibling", "↳ web", PEER]


def render(names=ORDER, selected=("↳ web",), *, stopped=False, action=None):
    rows = ["Apps: 2  ● 1 running  ○ 1 stopped" if stopped else "Apps: 2  ● 2 running  ○ 0 stopped"]
    if action:
        rows.append(action)
    rows.append("APP  CPU%  MEM  STATE  │ OPEN PORTS")
    for name in names:
        left = ("○ " + name + "  - — stopped" if stopped and name != PEER
                else "● " + name + "  0.0 12.1 MB running")
        if name in selected:
            left = "\x1b[48;2;159;226;191m" + left + "\x1b[0m"
        rows.append(left + " │")
    screen = pyte.Screen(150, 16)
    pyte.Stream(screen).feed("\r\n".join(rows))
    return screen


class InteractiveTopTests(unittest.TestCase):
    def test_exact_membership_and_single_highlight(self):
        self.assertEqual(table(render(), APP, PEER, "running"), (ORDER, "↳ web"))
        self.assertEqual(table(render(stopped=True), APP, PEER, "stopped"), (ORDER, "↳ web"))
        for order in [ORDER[:-1], ORDER + ["other"], ORDER + [PEER],
                      [GROUP, "↳ web", PEER, "↳ sibling"]]:
            with self.subTest(order=order):
                self.assertFalse(table(render(order), APP, PEER, "running"))
        for selected in [(), (PEER, "↳ web")]:
            self.assertFalse(table(render(selected=selected), APP, PEER, "running"))
        self.assertFalse(table(render(stopped=True), APP, PEER, "running"))

    def test_stop_requires_service_highlight_and_action_for_exact_group(self):
        status = "Stopping " + APP + "…"
        self.assertTrue(stopping_from_service(render(action=status), APP, PEER))
        for selection, action in [(GROUP, status), (PEER, status), ("↳ sibling", status),
                                  ("↳ web", "Stopping " + PEER + "…"), ("↳ web", None)]:
            self.assertFalse(stopping_from_service(render(selected=(selection,), action=action), APP, PEER))

    def test_ports_require_complete_selected_set(self):
        # The real panel clips both of these IDs to the same prefix.
        title = "APP │" + (" OPEN PORTS — " + APP)[:34]
        a, b = " │ tcp  0.0.0.0:1234", " │ tcp  0.0.0.0:2345"
        self.assertTrue(ports([title, a, b], APP, [1234, 2345]))
        self.assertTrue(ports([title, b, a], APP, [1234, 2345]))
        for panel in [[title, a], [title, a, a], [title, a, b, b], [title, a, b, " │ udp  0.0.0.0:4567"],
                      [title, a, b.replace("0.0.0.0", "127.0.0.1")]]:
            self.assertFalse(ports(panel, APP, [1234, 2345]))

    def test_delta_and_memory_must_be_sampled(self):
        initial = ["CPU(4)[    —]", "Mem[|||  850.0 MB/8.0 GB]"]
        next_frame = [initial[0].replace("—", "12.5%"), initial[1]]
        self.assertTrue(meters(initial, False))
        self.assertTrue(meters(next_frame, True))
        self.assertFalse(meters(initial, True))
        for invalid in [next_frame[:1], ["CPU(4)[102.0%]", initial[1]], [next_frame[0], "Mem[ 0 B/0 B]"]]:
            self.assertFalse(meters(invalid, True))

    def test_recovery_replaces_both_processes_and_preserves_peer(self):
        before = {"web": 11, "sibling": 12, "peer": 13}
        after = dict(web=21, sibling=22, peer=13)
        def replies(instances, count):
            return [dict(instance=i, requests=count) for i in instances]
        initial = replies(["web1", "sib1", "peer1"], 3)
        final = replies(["web2", "sib2", "peer1"], 7)
        require_recovery("peer", before, after, initial, final)
        for tasks, responses in [(dict(after, sibling=11), final), (dict(after, peer=33), final),
                                 (dict(after, foreign=44), final), (after, replies(["sib1", "sib2", "peer1"], 7)),
                                 (after, replies(["web2", "web2", "peer1"], 7)),
                                 (after, replies(["web2", "sib2", "peer2"], 7)), (after, initial)]:
            with self.assertRaises(ValueError):
                require_recovery("peer", before, tasks, initial, responses)

    def test_log_challenge_binds_service_and_complete_request(self):
        reply = dict(instance="a-uuid", requests=17, version="1.0.0")
        row = f"18:34:27 INFO [{APP}_web] INFO e2e stdout app={APP} instance=a-uuid version=1.0.0 request=17"
        self.assertTrue(record_visible([row], APP, "web", reply))
        for bad in [row + "0", row.replace("_web]", "_sibling]"), row.replace("app=" + APP, "app=" + PEER),
                    row.replace("instance=a-uuid", "instance=previous"), "18:34:27 WARN [foreign] echoed " + row]:
            self.assertFalse(record_visible([bad], APP, "web", reply))


if __name__ == "__main__":
    unittest.main()
