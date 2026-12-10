"""Project two observed ankles through a source-bound lens into the scanned room."""
import math

import numpy as np


class FloorProjection:
    def __init__(self, room):
        triangles, floors = [], []
        for mesh in room["meshes"]:
            vertices = np.asarray(mesh["vertices"], dtype=np.float64)
            indices = np.asarray(mesh["triangles"])
            if (indices.ndim != 2 or indices.shape[1] != 3 or indices.dtype.kind not in "iu"
                    or vertices.ndim != 2 or vertices.shape[1] != 3 or not np.isfinite(vertices).all()
                    or indices.min() < 0 or indices.max() >= len(vertices)):
                raise ValueError("Invalid room mesh")
            surface = vertices[indices]
            triangles.extend(surface)
            # Ignore a floor's vertical edges and underside for placement; these,
            # like all nonfloor surfaces, still occlude rays from the camera.
            upper = surface[:, :, 2].min(axis=1) >= vertices[:, 2].max() - .025
            floors.extend(upper & (mesh["category"].lower() == "floor"))
        if not any(floors):
            raise ValueError("Saved room has no scanned floor")
        surface = np.asarray(triangles)
        self.start = surface[:, 0]
        self.e1, self.e2 = surface[:, 1] - self.start, surface[:, 2] - self.start
        self.floor = np.asarray(floors)

    def hit(self, origin, ray):
        # Double-sided Möller–Trumbore intersections in the Z-up display frame.
        ray = ray / np.linalg.norm(ray)
        if ray[2] >= -.08:
            return None
        h = np.cross(ray, self.e2)
        det = np.einsum("ij,ij->i", self.e1, h)
        valid = np.abs(det) > 1e-8
        inv = np.divide(1., det, out=np.zeros_like(det), where=valid)
        delta = origin - self.start
        u = np.einsum("ij,ij->i", delta, h) * inv
        q = np.cross(delta, self.e1)
        v = (q @ ray) * inv
        depth = np.einsum("ij,ij->i", self.e2, q) * inv
        valid &= (u >= -1e-7) & (v >= -1e-7) & (u+v <= 1.+1e-7) & (depth > .015) & (depth < 30)
        if not valid.any():
            return None
        nearest = np.where(valid, depth, np.inf).min()
        if np.any(valid & ~self.floor & (depth <= nearest + .01)):
            return None
        return origin + ray * nearest

    def positions(self, pose, prediction, lens):
        width, height = prediction["image_width"], prediction["image_height"]
        fx, fy, cx, cy, distortion, source = scaled_lens(lens, width, height)
        orientation = np.column_stack((pose["right"], pose["down"], pose["forward"]))
        origin = np.asarray(pose["position_m"])
        positions = []
        for det in prediction["detections"]:
            ankles = [det["left_ankle"], det["right_ankle"]]
            if min(det["score"], *(k["confidence"] for k in ankles)) < .35:
                continue
            hits = []
            for k in ankles:
                x, y = k["x"], k["y"]
                if 0 <= x < width and 0 <= y < height:
                    xy = undistort((x-cx)/fx, (y-cy)/fy, distortion)
                    if xy is not None:
                        hit = self.hit(origin, orientation @ [*xy, 1.])
                        if hit is not None:
                            hits.append(hit)
            if len(hits) == 2 and np.linalg.norm(hits[0]-hits[1]) <= 1.2:
                positions.append(((hits[0]+hits[1]) * .5).tolist())
        return positions, source


def scaled_lens(lens, width, height):
    w, h = lens.get("width"), lens.get("height")
    if not w or not h or abs((w/h)/(width/height)-1) > .015:
        raise ValueError("No matching camera lens dimensions")
    if lens.get("measured"):
        profile = lens.get("profile") or {}
        k = np.asarray(profile.get("intrinsics"), dtype=float)
        d = np.asarray(profile.get("distortion"), dtype=float)
        if (profile.get("width") != w or profile.get("height") != h or k.shape != (4,) or d.shape != (5,)
                or not np.isfinite(k).all() or not np.isfinite(d).all() or min(k[:2]) <= 0):
            raise ValueError("Measured lens coefficients unavailable")
        fx, fy, cx, cy = k * [width/w, height/h, width/w, height/h]
        return fx, fy, cx, cy, d, "measured_checkerboard"
    fov = lens.get("nominal_horizontal_fov_deg")
    if not isinstance(fov, (int,float)) or not 20 <= fov <= 150:
        raise ValueError("Source-bound nominal lens unavailable")
    focal = width / (2 * math.tan(math.radians(fov)/2))
    return focal, focal, width/2, height/2, None, "nominal"


def undistort(xd, yd, distortion):
    if distortion is None:
        return xd, yd
    k1, k2, p1, p2, k3 = distortion
    x, y = xd, yd
    for _ in range(12):
        r2 = x*x+y*y
        radial = 1+r2*(k1+r2*(k2+r2*k3))
        if not .1 < radial < 10:
            return None
        tx = 2*p1*x*y+p2*(r2+2*x*x)
        ty = p1*(r2+2*y*y)+2*p2*x*y
        if max(abs(x*radial+tx-xd), abs(y*radial+ty-yd)) < 1e-6:
            return x, y
        x, y = (xd-tx)/radial, (yd-ty)/radial
    return None
