"""Verify a downloaded camera-only episode against the owned virtual camera's input."""
import argparse
import hashlib
import io
import json
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from uuid import UUID

# The private guest runs Python in isolated mode, which omits the script directory.
sys.path.insert(0, str(Path(__file__).resolve().parent))
from episode_download import load, require, verify_download


SOURCE = "v4l2:/dev/video63"
PIXELS_SHA256 = "b0e96f5d25aa27841425d96325a528a448fc9e7313c003914d96d5996acd0782"


def owned_camera_id(listing, label):
    listed, = listing["sources"]
    require((listed["id"], listed["kind"], listed["name"]) == (SOURCE, "camera", label)
            and listed["healthy"] is True, "discovery does not identify the owned camera")
    return listed["id"]


def indexed_stream(root, manifest, source_id, *, earliest_offset=0):
    stats, = manifest["sources"]
    camera = stats["source"]
    require((camera["id"], camera["kind"], camera["healthy"]) == (source_id, "camera", True), "manifest camera identity differs")
    require(camera["clock_domain"] == "GSTREAMER_PIPE/AGENT_RECEIPT"
            and manifest["canonical_clock"] == "CLOCK_BOOTTIME", "wrong capture clock")
    origin = manifest["request_boottime_nanos"]
    stop = manifest["capture_stopped_episode_nanos"]
    require(origin > 0 and 0 < stop <= manifest["stopped_episode_nanos"], "invalid capture interval")
    camera_files = set()
    for entry in manifest["files"]:
        if entry["path"].startswith("cameras/"):
            require(entry.get("source_id") == source_id, "camera file attributed to another source")
            camera_files.add(entry["path"])
    index_path, = [p for p in camera_files if re.fullmatch(r"cameras/[^/]+/index\.jsonl", p)]
    folder = Path(index_path).parent
    require(all(Path(p).parent == folder for p in camera_files), "unexpected second camera directory")
    segments = {p for p in camera_files if re.fullmatch(r"segment-[0-9]{6}\.h264", Path(p).name)}
    require(bool(segments), "no attributed H.264 segment")
    rows = [json.loads(line) for line in (root / index_path).read_bytes().splitlines()]
    require(len(rows) == stats["count"] and len(rows) >= 2, "camera source count differs from index")
    encoded = io.BytesIO()
    previous_id = 0
    first_time = rows[0]["canonical_episode_nanos"]
    previous_time = first_time
    # The pipe may split an access unit or deliver several in one read.
    # Reconstruct the complete stream before asking the decoder for pictures.
    opened = set()
    current = None
    offset = 0
    payload = b""
    for row in rows:
        t = row["canonical_episode_nanos"]
        require(earliest_offset <= previous_time <= t <= stop and t + origin == row["agent_receipt_boottime_nanos"]
                and row["canonical_uncertainty_nanos"] >= 0, "inconsistent canonical receipt")
        require(row["native_clock_domain"] == "CLOCK_REALTIME_AGENT_CAPTURE"
                and row["native_timestamp_nanos"] == row["agent_capture_realtime_nanos"] > 0
                and row["mapping_segment"] == "receipt-bracket-v1", "wrong timestamp provenance")
        require(row["sample_id"] > previous_id and row["codec"] == "VIDEO_CODEC_H264", "invalid sample identity or codec")
        segment = row["segment"]
        if segment != current:
            require(segment in segments and segment not in opened, "unknown or repeated segment")
            if current is not None:
                require(offset == len(payload), "unindexed segment tail")
            current = segment
            opened.add(segment)
            payload = (root / segment).read_bytes()
            offset = 0
        size = row["byte_size"]
        require(row["byte_offset"] == offset and 0 < size <= len(payload) - offset, "invalid index byte range")
        encoded.write(payload[offset:offset + size])
        offset += size
        previous_id, previous_time = row["sample_id"], t
    require(opened == segments and offset == len(payload), "incomplete segment coverage")
    require(first_time < previous_time, "capture timestamps never advanced")
    return encoded.getvalue(), len(rows), (first_time, previous_time)


def decode_phase(encoded, phase, pixels_file, decoder):
    source = pixels_file.read_bytes()
    require(hashlib.sha256(source).hexdigest() == PIXELS_SHA256, "wrong virtual-camera pixel fixture")
    pixels = {}
    exec(compile(source, str(pixels_file), "exec"), pixels)
    size = pixels["WIDTH"] * pixels["HEIGHT"] * 3 // 2
    launch, element = decoder
    pipeline = [launch, "-q", "fdsrc", "fd=0", "!", "typefind", "!", "h264parse", "!",
                "video/x-h264,stream-format=byte-stream,alignment=au", "!", element, "!",
                "video/x-raw,format=I420,width=320,height=240", "!", "fdsink", "fd=1", "sync=false"]
    counts = [0, 0]
    with tempfile.TemporaryFile() as output:
        subprocess.run(pipeline, input=encoded, stdout=output, check=True, timeout=20)
        output.seek(0)
        while frame := output.read(size):
            require(len(frame) == size, "partial decoded frame")
            for toggle in (0, 1):
                try:
                    pixels["decoded_receipt"](frame, phase, toggle)
                except ValueError:
                    continue
                counts[toggle] += 1
                break
            else:
                raise ValueError(f"unexpected decoded image in phase {phase}")
    require(all(counts), f"missing camera pattern in phase {phase}: {counts}")
    return counts


def verify_capture(workspace, episode, name, label, boot, phase, pixels_file, decoder):
    root = workspace / "complete"
    source_id = owned_camera_id(load(workspace / "sources.json"), label)
    manifest = verify_download(Path("complete"), episode, name, workspace)
    require(manifest["boot_id"] == boot, "episode belongs to a different boot")
    stats, = manifest["sources"]
    require(label in stats["source"]["detail"].split(), "direct recording lacks the owned camera label")
    encoded, count, times = indexed_stream(root, manifest, source_id)
    patterns = decode_phase(encoded, phase, pixels_file, decoder)
    return dict(episode=episode, source=SOURCE, label=label, boot=manifest["boot_id"], indexRows=count,
                firstReceiptOffset=times[0], lastReceiptOffset=times[1], origin=manifest["request_boottime_nanos"],
                sealed=manifest["stopped_episode_nanos"], encodedSHA256=hashlib.sha256(encoded).hexdigest(),
                phase=phase, decodedPatterns=patterns)


def verify_pair(first, second, label, boot, pixels_file, decoder=("/usr/bin/gst-launch-1.0", "openh264dec")):
    require(re.fullmatch(r"WdyCam[0-9a-f]{8}", label) and str(UUID(boot)) == boot, "invalid owner label or boot")
    require(first[1] != second[1] and first[2] != second[2], "capture reuse needs distinct episode identities")
    captures = []
    for (work, episode, name), phase in ((first, 0), (second, 2)):
        captures.append(verify_capture(Path(work), episode, name, label, boot, phase, pixels_file, decoder))
    earlier, later = captures
    require(earlier["origin"] + earlier["sealed"] <= later["origin"], "second capture overlaps the first")
    return [earlier, later]


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--first", nargs=3, metavar=("WORKSPACE", "ID", "NAME"), required=True)
    parser.add_argument("--second", nargs=3, metavar=("WORKSPACE", "ID", "NAME"), required=True)
    parser.add_argument("--label", required=True)
    parser.add_argument("--boot", required=True)
    parser.add_argument("--pixels", type=Path, required=True)
    args = parser.parse_args()
    print(json.dumps(verify_pair(args.first, args.second, args.label, args.boot, args.pixels)))
