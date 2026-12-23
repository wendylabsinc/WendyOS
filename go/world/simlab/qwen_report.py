"""Write an offline Go2 vision trial beside its recorded camera frames."""
import re
from html import escape
from math import isfinite
from pathlib import Path

STYLE = """
:root{color-scheme:light dark;font:16px/1.55 system-ui,sans-serif}
body{max-width:60rem;padding:2rem 1rem 4rem;margin:auto;color:CanvasText;background:Canvas}
h1,h2,p{margin:0 0 .6rem}h1{font-size:clamp(1.55rem,4vw,2.15rem)}
h2{font-size:1.12rem}figure{margin:0}
img{display:block;width:100%;height:auto;background:Canvas;border-radius:.35rem}
figcaption,dt,.context{color:color-mix(in srgb,CanvasText 70%,Canvas);font-size:.9rem}
figure figcaption{margin-top:.3rem}
section{padding:1.2rem 0;border-top:1px solid color-mix(in srgb,CanvasText 25%,Canvas)}
header{margin-bottom:1.3rem}header p:first-child{font-weight:600}
.step{display:grid;align-items:start;grid-template-columns:minmax(12rem,1fr) minmax(13rem,1fr);gap:1.2rem}
dl{display:flex;gap:.6rem 1.3rem;flex-wrap:wrap;margin:.8rem 0}
dd{margin:0;font-variant-numeric:tabular-nums}blockquote{margin:.3rem 0 .8rem}
.good{color:light-dark(#116146,#91e9c6)}.bad{color:light-dark(#9e2723,#ffaaa2)}
p,blockquote,dd{overflow-wrap:anywhere}.final{max-width:31rem}ul{padding-left:1.25rem;margin:.3rem 0}
@media(max-width:36rem){.step{grid-template-columns:1fr}body{padding-top:1rem}}
"""


def text(value):
    return escape(str(value), quote=True)


def status(result):
    if result is True:
        return '<strong class="good">Passed</strong>'
    if result is False:
        return '<strong class="bad">Failed</strong>'
    return 'Unscored'


def frame(directory, name, label):
    if (not isinstance(name, str) or not re.fullmatch(r"frame-[0-9]+\.jpg", name)
            or not (directory / name).is_file() or (directory / name).is_symlink()):
        return f'<p class="context">{text(label)} unavailable</p>'
    return (f'<figure><img src="{name}" alt="{text(label)}">'
            f'<figcaption>{text(label)}</figcaption></figure>')


def measure(value, format_spec, unit):
    if not isinstance(value, (int, float)) or isinstance(value, bool) or not isfinite(value):
        return 'Unavailable'
    return f'{value:{format_spec}}{unit}'


def proximity_section(proximity):
    target = text(proximity.get("target", "Unknown target"))
    result = status(proximity.get("passed"))
    fields = (("Maximum final distance", "max_m"), ("Initial", "initial_m"),
              ("Closest recorded", "closest_m"), ("Final", "final_m"))
    stats = "".join(f'<div><dt>{label}</dt><dd>{measure(proximity.get(key), ".6g", " m")}</dd></div>'
                    for label, key in fields)
    geoms = proximity.get("geoms") or []
    geometry = ""
    if geoms:
        names = ", ".join(text(name) for name in geoms)
        geometry = f'<details><summary>Target geometry</summary><p>{names}</p></details>'
    return (f'<section><h2>Distance to {target} · {result}</h2>'
            f'<p>Clearance between the Go2 and the target surfaces.</p><dl>{stats}</dl>'
            f'{geometry}</section>')


def action_row(directory, step, index):
    motion = step.get("motion", {})
    action = str(step.get("action", "Unavailable")).replace("_", " ")
    values = [
        ('Forward', measure(motion.get('forward_m'), '+.3f', ' m')),
        ('Left', measure(motion.get('left_m'), '+.3f', ' m')),
        ('Yaw', measure(motion.get('yaw_deg'), '+.1f', '°')),
        ('Model time', measure(step.get('latency_s'), '.2f', ' s')),
    ]
    if "proximity_m" in step:
        values.append(("Target clearance after action", measure(step["proximity_m"], ".6g", " m")))
    stats = ''.join(f'<div><dt>{label}</dt><dd>{value}</dd></div>' for label, value in values)
    return f"""
<section class="step">
  {frame(directory, step.get("frame"), f"Camera frame before action {index}")}
  <div><h2>Action {index} · {text(action)}</h2><div class="context">Model observation</div>
  <blockquote>{text(step.get("observation", "Unavailable"))}</blockquote>
  <dl>{stats}</dl><p>Motion check · {status(step.get("motion_ok"))}</p></div>
</section>"""


def write_report(report, trial_dir):
    """Return the path to the trial's index.html. JPEGs remain relative to it."""
    directory = Path(trial_dir)
    title = 'Go2 vision trial'
    parts = [
        '<!doctype html><html lang="en"><meta charset="utf-8">',
        '<meta name="viewport" content="width=device-width,initial-scale=1">',
        f'<title>{title}</title><style>{STYLE}</style><body><main>',
        f'<header><h1>{title} · {status(report.get("passed"))}</h1>',
        f'<p>{text(report.get("goal", ""))}</p>',
        (f'<p class="context">{text(report.get("model", "Unknown model"))} · '
        f'MuJoCo {text(report.get("engine", "unknown"))} · '
        f'{text(report.get("camera", "Unknown camera"))}</p></header>'),
    ]
    proximity = report.get("proximity")
    if proximity is not None:
        parts.append(proximity_section(proximity))
    elif report.get("expected") is None:
        parts.append("<p>Checks cover the remote commands and measured motion. Review the frames to judge the goal.</p>")
    if report.get("error"):
        parts.append(f'<section><h2>Trial error</h2><p>{text(report["error"])}</p></section>')
    if report.get("entity_session") == "entities/session.json" and (directory / "entities/session.json").is_file():
        parts.append('<p><a href="entities/session.json">Device runtime receipt</a></p>')
    parts.extend(action_row(directory, step, i) for i, step in enumerate(report.get("steps", ()), 1))
    if report.get("final_frame"):
        parts.append('<section class="final"><h2>Final camera view</h2>')
        parts.append(frame(directory, report['final_frame'], 'Camera frame at the end of the trial'))
        parts.append('</section>')
    if report.get("checks"):
        parts.append('<section><h2>Trial checks</h2><ul>')
        for key, result in report['checks'].items():
            label = key.replace('_', ' ').capitalize()
            parts.append(f'<li>{text(label)} · {status(result)}</li>')
        parts.append('</ul></section>')
    if (directory / 'report.json').is_file():
        parts.append('<p><a href="report.json">View trial data</a></p>')
    parts.append('</main></body></html>')
    destination = directory / 'index.html'
    destination.write_text('\n'.join(parts), encoding='utf-8')
    return destination
