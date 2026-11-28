"""Write offline reports from a deployed Go2 app's camera frames and MuJoCo score."""

import re
from pathlib import Path

from ..qwen_report import STYLE, frame, measure, status, text


def page(directory, title, content):
    destination = Path(directory) / "index.html"
    destination.write_text(
        f'<!doctype html><html lang="en"><meta charset="utf-8">'
        f'<meta name="viewport" content="width=device-width,initial-scale=1">'
        f'<title>{text(title)}</title><style>{STYLE}'
        'table{border-collapse:collapse;width:100%}th,td{text-align:left;padding:.4rem}'
        'tbody tr{border-top:1px solid color-mix(in srgb,CanvasText 25%,Canvas)}'
        f'</style><body><main>{content}</main></body></html>',
        encoding="utf-8",
    )
    return destination


def clearance(physical, key):
    return measure(physical.get(key), ".3f", " m")


def contact(physical):
    if physical.get("touched_target") is True:
        return "Yes"
    if physical.get("touched_target") is False:
        return "No"
    return "Unknown"


def write_report(directory, report):
    directory = Path(directory)
    title = f"{report['policy']} · {report['layout']} layout"
    physical = report.get("physical") or {}
    stats = (
        ("Starting clearance", clearance(physical, "initial_clearance_m")),
        ("Final clearance", clearance(physical, "final_clearance_m")),
        ("Maximum final clearance", clearance(physical, "threshold_m")),
        ("Touched the box", contact(physical)),
        ("Robot stopped", status(physical.get("stopped"))),
        ("Time settled", measure(physical.get("settled_s"), ".2f", " s")),
    )
    fields = "".join(f'<div><dt>{label}</dt><dd>{value}</dd></div>' for label, value in stats)
    context = " · ".join(text(report[key]) for key in ("model", "camera", "engine") if report.get(key))
    parts = [
        f'<header><h1>{text(title)} · {status(report.get("passed"))}</h1>'
        f'<p>Approach the tan floor box and stop within 0.85 m without touching it.</p>'
        f'<p class="context">{context}</p></header>',
        f'<section><h2>MuJoCo measurements</h2><dl>{fields}</dl></section>',
    ]
    if report.get("error"):
        parts.append(f'<section><h2>Trial error</h2><p>{text(report["error"])}</p></section>')
    if report.get("checks"):
        checks = "".join(
            f'<li>{text(key.replace("_", " ").capitalize())} · {status(result)}</li>'
            for key, result in report["checks"].items()
        )
        parts.append(f'<section><h2>Trial checks</h2><ul>{checks}</ul></section>')
    for index, step in enumerate(report.get("steps", []), 1):
        label = f'Camera frame {step["sequence"]}' if "sequence" in step else "Go2 front camera"
        action = text(step["action"].replace("_", " "))
        observation = text(step.get("observation", ""))
        parts.append(f'<section class="step">{frame(directory, step.get("frame"), label)}'
                     f'<div><h2>Action {index} · {action}</h2><p>{observation}</p></div></section>')
    if report.get("final_frame"):
        parts.append('<section class="final"><h2>Final view</h2>'
                     + frame(directory, report["final_frame"], "Go2 front camera after settling") + '</section>')
    evidence = (("report.json", "Trial data"), ("deploy.log", "Wendy deployment"),
                ("error.log", "Error details"))
    parts.append("<p>" + " · ".join(f'<a href="{name}">{label}</a>' for name, label in evidence
                                    if (directory / name).is_file()) + "</p>")
    return page(directory, title, "".join(parts))


def write_index(directory, reports):
    rows = []
    for report in reports:
        label = text(f"{report['policy']} · {report['layout']}")
        folder = f"{report['policy']}-{report['layout']}"
        if re.fullmatch(r"[a-zA-Z0-9_-]+", folder) and (Path(directory) / folder / "index.html").is_file():
            label = f'<a href="{folder}/index.html">{label}</a>'
        physical = report.get("physical") or {}
        rows.append(f'<tr><th scope="row">{label}</th><td>{status(report.get("passed"))}</td>'
                    f'<td>{clearance(physical, "final_clearance_m")}</td><td>{contact(physical)}</td></tr>')
    title = "Deployed Go2 approach trials"
    content = (f'<header><h1>{title}</h1><p>Approach the tan floor box and stop within '
               '0.85 m without touching it.</p></header><table><thead><tr><th>Controller and layout</th>'
               '<th>Result</th><th>Final clearance</th><th>Box contact</th></tr></thead>'
               f'<tbody>{"".join(rows)}</tbody></table>')
    return page(directory, title, content)
