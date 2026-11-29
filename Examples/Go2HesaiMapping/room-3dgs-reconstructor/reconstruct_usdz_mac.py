#!/usr/bin/env python3
"""Pull Go2 Hesai SLAM + RGB keyframes and prepare photorealistic outputs on macOS & DGX Spark.

Outputs:
  1. Metric Hesai point cloud & exact room bounding box (points3d.ply)
  2. Clean stationary RGB keyframes folder (images/) ready for macOS RealityKit
     Photogrammetry (Wendy Sites -> "Reconstruct from Photos" -> textured .usdz)
  3. Optional automatic upload to DGX Spark (http://10.10.20.46:8895) for
     colored 3D mesh (.glb/.obj) + 3D Gaussian Splat (.ply).
"""
import argparse
import io
import json
import tarfile
import time
import urllib.request
from pathlib import Path


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--go2", default="http://192.168.123.18:8899", help="Go2 Hesai SLAM endpoint")
    ap.add_argument("--spark", default="http://10.10.20.46:8895", help="DGX Spark reconstructor endpoint (empty to skip)")
    ap.add_argument("--out", default="/Users/smile/.gemini/antigravity/scratch/go2-room-export", help="Local output folder")
    args = ap.parse_args()

    out = Path(args.out)
    out.mkdir(parents=True, exist_ok=True)
    url = args.go2.rstrip("/") + "/capture.tar.gz"
    print(f"Downloading {url} ...")
    tar_bytes = urllib.request.urlopen(url, timeout=20).read()
    (out / "capture.tar.gz").write_bytes(tar_bytes)
    with tarfile.open(fileobj=io.BytesIO(tar_bytes), mode="r:gz") as tf:
        tf.extractall(out, filter="data")

    imgs = sorted((out / "images").glob("*.jpg")) if (out / "images").exists() else []
    print(f"Extracted {len(imgs)} posed RGB keyframes -> {out / 'images'}")
    print(f"Metric Hesai SLAM point cloud       -> {out / 'points3d.ply'}")
    print(f"3DGS / Nerfstudio camera poses      -> {out / 'transforms.json'}")
    print("\nFor a textured photorealistic .usdz on macOS:")
    print(f"  Open WendyDesktop -> Sites -> Reconstruct from Photos -> choose: {out / 'images'}")

    if args.spark:
        try:
            req = urllib.request.Request(
                args.spark.rstrip("/") + "/reconstruct",
                data=tar_bytes,
                method="POST",
                headers={"Content-Type": "application/gzip"},
            )
            job = json.loads(urllib.request.urlopen(req, timeout=20).read().decode())
            jid = job["id"]
            print(f"\nSubmitted DGX Spark reconstruction job {jid} ...")
            for _ in range(60):
                st = json.loads(urllib.request.urlopen(f"{args.spark.rstrip('/')}/jobs/{jid}", timeout=10).read().decode())
                if st.get("status") in ("completed", "failed"):
                    print(json.dumps(st, indent=2))
                    if st.get("status") == "completed":
                        for key in ("room_mesh_glb", "room_splat_ply", "fused_rgb_ply"):
                            rel = st["outputs"][key]
                            dest = out / Path(rel).name
                            dest.write_bytes(urllib.request.urlopen(args.spark.rstrip("/") + rel, timeout=20).read())
                            print(f"Saved {dest}")
                    break
                time.sleep(0.5)
        except Exception as exc:
            print(f"Spark upload skipped/failed ({exc}); local capture is saved in {out}")


if __name__ == "__main__":
    main()
