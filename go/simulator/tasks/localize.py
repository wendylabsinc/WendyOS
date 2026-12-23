"""Run the standard demo G1 localizer against the simulator's ROS observations."""

import os
import tempfile
import threading
import time

import numpy as np
from go2_localization import rotation


def preview_from_room(room):
    """Describe the imported simulation geometry using the standard preview contract."""
    meshes = []
    for box in room["boxes"]:
        width, depth, height = box["size"]
        xy = np.array(
            [[-width, -depth], [width, -depth], [width, depth], [-width, depth]]
        ) @ rotation(box["a"]).T + [box["x"], box["y"]]
        vertices = [
            [float(x), float(y), box["z"] + z] for z in (-height, height) for x, y in xy
        ]
        triangles = [[i, j, j + 4] for i, j in ((0, 1), (1, 2), (2, 3), (3, 0))]
        triangles += [[i, j + 4, i + 4] for i, j in ((0, 1), (1, 2), (2, 3), (3, 0))]
        triangles += [[0, 2, 1], [0, 3, 2], [4, 5, 6], [4, 6, 7]]
        meshes.append(
            {
                "category": box["category"],
                "name": box["name"],
                "vertices": vertices,
                "triangles": triangles,
            }
        )
    for index, triangle in enumerate(room["floors"]):
        meshes.append(
            {
                "category": "Floor",
                "name": f"Floor {index}",
                "vertices": [[*point, 0] for point in triangle],
                "triangles": [[0, 1, 2]],
            }
        )
    # The simulator uses floor-relative boxes and an origin offset. Bind the
    # preview to that geometry, preserving its archive and scene provenance.
    return {
        "schema": "wendy.site-preview.v1",
        "name": room["name"],
        "site_id": "simulation:" + room["archive"],
        "model_revision": room["revision"],
        "model_sha256": room["revision"],
        "meshes": meshes,
    }


def matcher_process(pipe, map_data, episode, begin, config=None):
    """Adapt ROS inputs and report the unchanged standard localizer's output."""
    stopping = threading.Event()
    sensors = worker = None
    ros_started = False
    try:
        with tempfile.TemporaryDirectory(prefix="g1-localization-") as state_dir:
            # Select before import so each trial starts with an empty learned map.
            os.environ["G1_SITE_STATE_DIR"] = state_dir
            import rclpy
            from g1_site_localization import G1SiteLocalization
            from localize_sensors import EpisodeSensors

            rclpy.init()
            ros_started = True
            localizer = G1SiteLocalization(preview_from_room(map_data), url="")
            sensors = EpisodeSensors(episode, begin, localizer, config)
            from transport_faults import ReportingPipe
            pipe = ReportingPipe(pipe, sensors)
            worker = threading.Thread(
                target=localizer.align, args=(stopping,), daemon=True
            )
            worker.start()
            next_report = 0.0
            while not stopping.is_set():
                if pipe.poll(0.01) and pipe.recv() is None:
                    break
                sensors.spin()
                if not worker.is_alive():
                    raise RuntimeError("Standard G1 localization worker exited")
                now = time.monotonic()
                if now >= next_report:
                    status = localizer.status()
                    pipe.send(
                        {
                            "status": status,
                            "travel_m": sensors.travel,
                            "captured_unix_s": time.time(),
                            "captured_monotonic_s": time.monotonic(),
                        }
                    )
                    next_report = now + 0.2
    except (EOFError, BrokenPipeError):
        pass
    except (
        OSError,
        ValueError,
        RuntimeError,
        TypeError,
        KeyError,
        ImportError,
    ) as error:
        try:
            pipe.send({"error": f"{type(error).__name__}: {error}"})
        except (EOFError, BrokenPipeError):
            pass
    finally:
        stopping.set()
        if worker is not None:
            worker.join(timeout=2)
        if sensors is not None:
            sensors.close()
        if ros_started:
            rclpy.shutdown()
        pipe.close()
