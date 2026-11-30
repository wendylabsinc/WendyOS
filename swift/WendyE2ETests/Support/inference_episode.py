"""Compare downloaded episode records and decoded pictures with the COCO camera input."""
import hashlib
import json
import math
from pathlib import Path
import subprocess
import tempfile

from camera_episode import SOURCE, indexed_stream, owned_camera_id
from episode_download import load, require, verify_download

MODEL = "facebook/detr-resnet-50"
REV = "1d5f47bd3bdd2c4bbfa585418ffe6da5028b4c0b"
EVENT = "person_detected"
PHOTOS = Path("/root/wendy-inference-qualification/assets/photos")
PINS = {"negative": "645b80150974a638bff69dd39621b06f52fa1d14d1a876e4c704f5400fecffdd",
        "positive": "85dccfdbe17c85de7f7fe341de01c3995e83ed5f64073c3966ed82b3035927bb"}


def inputs(directory=PHOTOS):
    result = {p: (directory / (p + ".yuyv")).read_bytes() for p in PINS}
    for phase, frame in result.items():
        require(len(frame) == 153600 and hashlib.sha256(frame).hexdigest() == PINS[phase], "wrong COCO camera input")
    return result


def signature(frame, packed):
    # Sample luma and both chroma channels across the whole picture, away from boundaries.
    out = []
    for y in range(4, 240, 8):
        for x in range(4, 320, 8):
            i = y * 320 + x
            if packed:
                out.extend((frame[2*i], frame[2*i+1], frame[2*i+3]))
            else:
                uv = y//2 * 160 + x//2
                out.extend((frame[i], frame[76800+uv], frame[96000+uv]))
    return bytes(out)


def decode(encoded, expected, *, directory=PHOTOS, decoder=("/usr/bin/gst-launch-1.0", "openh264dec")):
    refs = {p: signature(f, True) for p, f in inputs(directory).items()}
    groups = []
    with tempfile.TemporaryFile() as out:
        subprocess.run([decoder[0],"-q","fdsrc","fd=0","!","typefind","!","h264parse","!",
                        "video/x-h264,stream-format=byte-stream,alignment=au","!",decoder[1],"!",
                        "video/x-raw,format=I420,width=320,height=240","!","fdsink","fd=1","sync=false"],
                       input=encoded,stdout=out,check=True,timeout=20)
        out.seek(0)
        while frame := out.read(115200):
            require(len(frame) == 115200, "partial I420 picture")
            sig = signature(frame, False)
            matches = [p for p, ref in refs.items() if sum(abs(a-b) for a,b in zip(ref,sig)) < len(sig)*9]
            require(len(matches) == 1, "recorded picture does not uniquely match a COCO input")
            if not groups or groups[-1][0] != matches[0]:
                groups.append([matches[0],0])
            groups[-1][1] += 1
    require([p for p,_ in groups] == expected and all(n >= 2 for _,n in groups), f"decoded phases differ: {groups}")
    return groups


def box_matches(box):
    # Independent COCO val2017 annotation 442619 (image 785, xywh in the original 640 x 425).
    a = (280.79/2, 44.73*240/425, (280.79+218.70)/2, (44.73+346.68)*240/425)
    x,y,r,b = box
    if not all(math.isfinite(v) for v in box) or not (r > x and b > y):
        return False
    common = max(0,min(r,a[2])-max(x,a[0]))*max(0,min(b,a[3])-max(y,a[1]))
    return common / ((r-x)*(b-y)+(a[2]-a[0])*(a[3]-a[1])-common) >= .5


def verify(work, ident, name, revision, owner, positive_at, negative_at, disarmed=False):
    dest = work / ident
    manifest = verify_download(Path("complete"),ident,name,dest)
    expression = "manual" if disarmed else "event:"+EVENT
    reason = "peer-check" if disarmed else expression
    t = manifest["trigger"]
    require((t["campaign_name"],t["campaign_revision"],t["expression"],t["reason"]) ==
            (name,revision,expression,reason) and manifest["boot_id"] == owner["boot"], "wrong trigger or boot")
    source_id = owned_camera_id(load(work/"sources.json"),owner["label"])
    stats = {s["source"]["id"]: s for s in manifest["sources"]}
    require(len(manifest["sources"]) == 2 and set(stats) == {source_id,"applications"}, "unexpected sources")
    camera_manifest = dict(manifest, sources=[stats[source_id]])
    earliest = (positive_at if disarmed else negative_at) - manifest["request_boottime_nanos"]
    encoded, count, times = indexed_stream(dest/"complete",camera_manifest,source_id,earliest_offset=earliest)
    groups = decode(encoded, ["positive"] if disarmed else ["negative","positive"])
    root = dest/"complete"
    event_files = [f for f in manifest["files"] if f["path"] == "events.jsonl"]
    require(all(f.get("source_id") == "applications" for f in event_files), "wrong event attribution")
    rows = [json.loads(l) for l in (root/"events.jsonl").read_bytes().splitlines()] if event_files else []
    require(len(rows) == stats["applications"].get("count",0), "application record count differs")
    if disarmed:
        require(not rows, "private peer recorded application activity while detector was disarmed")
    else:
        origin = manifest["request_boottime_nanos"]
        require(negative_at <= origin+times[0] < positive_at <= origin+times[1], "image transition outside camera index")
        events = []
        positives = []
        negatives = []
        for row in rows:
            a = row["attributes"]
            require((row["version"],row["app_id"],row["model"],a["campaign"],a["model_version"],a["source_id"]) ==
                    (1,"sh.wendy.campaign."+name,MODEL,name,REV,SOURCE), "foreign prediction")
            require((a["width"],a["height"],a["accelerator"],a["precision"],a["runtime_results_dropped"]) ==
                    (320,240,"cpu","fp32",0) and a["input_reference_status"] ==
                    "encoded_stream_decode_does_not_preserve_sample_ids", "wrong prediction provenance")
            stamp = row["agent_receipt_boottime_nanos"]
            require(stamp == origin + row["episode_nanos"], "inconsistent record clock")
            ds = a["detections"] or []
            if ds:
                require(stamp >= positive_at and all(d["label"] == "person" and .9 <= d["score"] <= 1
                        and len(d["box"]) == 4 and all(math.isfinite(v) for v in d["box"]) for d in ds)
                        and any(box_matches(d["box"]) for d in ds), "positive failed annotation or phase")
            if row["type"] == "event":
                require(row["name"] == EVENT and ds, "wrong event")
                events.append(row)
            else:
                require(row["type"] == "prediction", "unexpected record type")
                (positives if ds else negatives).append(row)
        trigger, = events
        require(any(r["attributes"] == trigger["attributes"] and r["agent_receipt_boottime_nanos"] <=
                    trigger["agent_receipt_boottime_nanos"] for r in positives), "no matching triggering prediction")
        cleared = [r["agent_receipt_boottime_nanos"] for r in negatives if negative_at <= r["agent_receipt_boottime_nanos"] < positive_at]
        require(len(cleared) >= 2 and max(cleared)-min(cleared) >= 2_000_000_000, "no sustained negative scoring")
        require(all(r["agent_receipt_boottime_nanos"] < trigger["agent_receipt_boottime_nanos"]
                    for r in negatives), "empty prediction after the person appeared")
        require(any(r["agent_receipt_boottime_nanos"] > trigger["agent_receipt_boottime_nanos"] + 4_000_000_000
                    for r in positives), "no positive scoring beyond cooldown")
    return dict(id=ident, groups=groups, samples=count, records=len(rows), sha256=hashlib.sha256(encoded).hexdigest())
