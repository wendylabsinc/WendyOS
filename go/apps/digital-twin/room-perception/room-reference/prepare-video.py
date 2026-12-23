#!/usr/bin/env python3
"""Sample a private room video; preserve hashes and never imply metric scale."""
import argparse
import hashlib
import json
import pathlib
import subprocess
import tarfile


def sha(path):
    with open(path, "rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("video", type=pathlib.Path)
    parser.add_argument("output", type=pathlib.Path)
    parser.add_argument("--fps", type=float, default=2)
    parser.add_argument("--max-frames", type=int, default=240)
    args = parser.parse_args()
    if not 0.5 <= args.fps <= 5 or not 20 <= args.max_frames <= 600:
        parser.error("fps must be 0.5–5; max-frames must be 20–600")
    args.output.mkdir(parents=True, exist_ok=True)
    images = args.output / "images"
    images.mkdir(exist_ok=True)
    if any(images.iterdir()):
        parser.error("output images directory must be empty")
    subprocess.run(["ffmpeg", "-hide_banner", "-loglevel", "error", "-i", str(args.video),
                    "-vf", f"fps={args.fps},scale=1280:1280:force_original_aspect_ratio=decrease",
                    "-frames:v", str(args.max_frames), "-q:v", "2", str(images / "%06d.jpg")], check=True)
    frames = sorted(images.glob("*.jpg"))
    if len(frames) < 20:
        raise ValueError("fewer than 20 sampled frames")
    manifest = {"schema": 1, "source_sha256": sha(args.video), "fps": args.fps,
                "scale": "unknown until independently registered to metric map",
                "frames": [{"name": p.name, "time_s": i / args.fps, "sha256": sha(p)}
                           for i, p in enumerate(frames)]}
    (args.output / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")
    with tarfile.open(args.output / "frames.tar.gz", "w:gz") as archive:
        archive.add(images, arcname="images")
        archive.add(args.output / "manifest.json", arcname="manifest.json")
    print(json.dumps({"frames": len(frames), "archive": str(args.output / "frames.tar.gz"),
                      "sha256": sha(args.output / "frames.tar.gz")}))


if __name__ == "__main__":
    main()
