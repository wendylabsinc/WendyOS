import unittest

from house.appcheck import validate


class AppCheckTests(unittest.TestCase):
    state = {"sensors": {"solar_watts": 2400, "house_load_watts": 250}}

    def test_live_chart_and_zero_solar(self):
        source = """<canvas id="plot"></canvas><script>
        const canvas=document.getElementById('plot');
        const ctx=canvas.getContext('2d');
        window.addEventListener('message',e=>{
          const s=e.data.state.sensors;
          ctx.fillRect(0,0,500*s.solar_watts/Math.max(1,s.solar_watts,s.house_load_watts),20);
        });</script>"""
        self.assertEqual(validate(source, self.state)["state_samples"], 2)

    def test_broken_or_external_programs(self):
        for source in ["<script>function broken(</script>",
                       "<script>new Chart({})</script>",
                       '<script src="https://example.com/chart.js"></script>',
                       "<script>window.addEventListener('message',()=>document.body.getContext().fillRect(0,0,Infinity,20))</script>"]:
            with self.subTest(source=source), self.assertRaises(ValueError):
                validate(source, self.state)

    def test_runaway_program_and_host_access(self):
        for source in ["<script>while(true){}</script>", "<script>require('fs').readFileSync('/etc/passwd')</script>"]:
            with self.subTest(source=source), self.assertRaises(ValueError):
                validate(source, self.state)
