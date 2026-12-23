"""Image-only fixed-camera localization. No query truth or query depth inputs."""
import math
import cv2
import numpy as np
from scipy.optimize import least_squares


def intrinsics(width, height, hfov_deg):
    if not 10 < hfov_deg < 170:
        raise ValueError("Horizontal FoV must be between 10 and 170 degrees")
    f = width / (2 * math.tan(math.radians(hfov_deg) / 2))
    return np.array([[f, 0, (width - 1) / 2], [0, f, (height - 1) / 2], [0, 0, 1.]])


def pose_uncertainty(xyz, parameters, K, pixel_sigma):
    """Linearized pose sensitivity, conditional on correct metric landmarks.

    A conservative pixel-noise floor includes reference lifting error. This is
    an observability gate, not a calibrated probability of real-world accuracy.
    """
    p = parameters
    jac = cv2.projectPoints(xyz, p[:3], p[3:6], K, None)[1]
    J = jac[:, :6]
    if len(p) == 7:
        J = np.column_stack((J, (jac[:, 6]+jac[:, 7])*K[0, 0]))
    _, singular, vt = np.linalg.svd(J, full_matrices=False)
    if singular[-1] < singular[0]*1e-8:
        return dict(position_radius_m=float('inf'), orientation_radius_deg=float('inf'))
    covariance = (vt.T * (max(2., pixel_sigma)/singular)**2) @ vt
    R = cv2.Rodrigues(p[:3])[0]
    center = -R.T @ p[3:6]
    transform = np.zeros((6, len(p)))
    for i in range(6):
        shifted = p.copy()
        shifted[i] += 1e-5
        other_R = cv2.Rodrigues(shifted[:3])[0]
        transform[:3, i] = (-other_R.T @ shifted[3:6]-center)/1e-5
        # Antisymmetric part avoids Rodrigues' near-zero angle truncation.
        delta = other_R.T @ R
        transform[3:, i] = np.array([delta[2, 1]-delta[1, 2], delta[0, 2]-delta[2, 0], delta[1, 0]-delta[0, 1]]) / 2e-5
    pose_cov = transform @ covariance @ transform.T
    return dict(position_radius_m=float(np.sqrt(7.815*max(0., np.linalg.eigvalsh(pose_cov[:3, :3])[-1]))),
                orientation_radius_deg=float(np.degrees(np.sqrt(7.815*max(0., np.linalg.eigvalsh(pose_cov[3:, 3:])[-1])))))


def landmarks(views):
    """Lift SIFT features from registered reference RGB and metric optical-Z depth.

    Each view supplies image, depth, K and camera_to_world in OpenCV axes.
    Gaussian-rendered references must already be registered to the metric site.
    """
    sift = cv2.SIFT_create(nfeatures=3000)
    xyz, descriptors = [], []
    for view in views:
        image, depth = view['image'], view['depth']
        if depth.shape != image.shape[:2]:
            raise ValueError("Reference RGB/depth dimensions differ")
        keys, desc = sift.detectAndCompute(image, None)
        if desc is None:
            continue
        Kinv = np.linalg.inv(view['K'])
        T = np.asarray(view['camera_to_world'])
        for key, descriptor in zip(keys, desc):
            x, y = key.pt
            ix, iy = round(x), round(y)
            if not (1 <= ix < depth.shape[1]-1 and 1 <= iy < depth.shape[0]-1):
                continue
            patch = depth[iy-1:iy+2, ix-1:ix+2]
            z = float(depth[iy, ix])
            # Silhouette depth interpolates unrelated surfaces. Do not lift it.
            if not np.isfinite(patch).all() or not .1 < z < 40 or np.ptp(patch) > .05 * z:
                continue
            p = (Kinv @ [x, y, 1.]) * z
            xyz.append(T[:3, :3] @ p + T[:3, 3])
            descriptors.append(descriptor)
    return np.asarray(xyz).reshape(-1, 3), np.asarray(descriptors, dtype=np.float32).reshape(-1, 128)


def correspondences(image, reference):
    xyz, descriptors = reference
    keys, query = cv2.SIFT_create(nfeatures=3000).detectAndCompute(image, None)
    if query is None or len(descriptors) < 2:
        return np.empty((0, 3)), np.empty((0, 2))
    pairs = cv2.BFMatcher().knnMatch(query, descriptors, k=2)
    # One reference landmark cannot support several query pixels.
    best = {}
    for pair in pairs:
        if len(pair) == 2 and pair[0].distance < .72 * pair[1].distance:
            m = pair[0]
            if m.trainIdx not in best or m.distance < best[m.trainIdx].distance:
                best[m.trainIdx] = m
    return (np.asarray([xyz[m.trainIdx] for m in best.values()]).reshape(-1, 3),
            np.asarray([keys[m.queryIdx].pt for m in best.values()]).reshape(-1, 2))


def solve(xyz, pixels, width, height, known_K=None, fov_range=(35., 110.), *, unique_support=False):
    """PnP RANSAC with focal search and joint refinement when K is withheld.

    Unknown FoV still assumes square pixels, centered principal point and a
    rectified image. This is not arbitrary unknown-lens calibration.
    """
    xyz, pixels = np.asarray(xyz, dtype=float), np.asarray(pixels, dtype=float)
    result = dict(confident=False, refusal=None, matches=len(xyz), fov_known=known_K is not None)
    if len(xyz) < (12 if unique_support else 16):
        return {**result, 'refusal': 'insufficient_matches'}
    if not np.isfinite(xyz).all() or not np.isfinite(pixels).all():
        raise ValueError("Nonfinite correspondences")
    if known_K is None and np.linalg.svd(xyz - xyz.mean(0), compute_uv=False)[-1] < .05:
        return {**result, 'refusal': 'unknown_fov_degenerate_geometry'}
    lo, hi = fov_range
    if not 10 < lo < hi < 170:
        raise ValueError("Invalid FoV search interval")
    # Deterministic disjoint fit/check sets. Check pixels never enter refinement.
    check = np.arange(len(xyz)) % (3 if unique_support else 4) == 0
    fit = ~check
    candidates = []
    uncertain = False
    Ks = [np.asarray(known_K, dtype=float)] if known_K is not None else [intrinsics(width, height, f) for f in np.linspace(lo, hi, 16)]
    for K in Ks:
        cv2.setRNGSeed(7)
        ok, r, t, ids = cv2.solvePnPRansac(xyz[fit], pixels[fit], K, None,
            iterationsCount=512 if unique_support else 2000, reprojectionError=3., confidence=.999, flags=cv2.SOLVEPNP_EPNP)
        if not ok or ids is None or len(ids) < (8 if unique_support else 10):
            continue
        if unique_support and len(ids) < .5 * int(fit.sum()):
            continue
        if unique_support:
            initial_pixels = cv2.projectPoints(xyz[check], r, t, K, None)[0].reshape(-1, 2)
            if np.mean(np.linalg.norm(initial_pixels-pixels[check], axis=1) < 12.) < .5:
                continue
        indices = np.flatnonzero(fit)[ids.ravel()]
        initial = np.r_[r.ravel(), t.ravel()]
        unknown = known_K is None
        if unknown:
            initial = np.r_[initial, math.log(K[0, 0])]
        def unpack(p):
            k = K.copy()
            if unknown:
                k[0, 0] = k[1, 1] = math.exp(p[6])
            return k
        def residual(p):
            projected, _ = cv2.projectPoints(xyz[indices], p[:3], p[3:6], unpack(p), None)
            return (projected.reshape(-1, 2) - pixels[indices]).ravel()
        lower, upper = np.full(len(initial), -np.inf), np.full(len(initial), np.inf)
        if unknown:
            lower[-1] = math.log(intrinsics(width, height, hi)[0, 0])
            upper[-1] = math.log(intrinsics(width, height, lo)[0, 0])
        opt = least_squares(residual, np.clip(initial, lower, upper), bounds=(lower, upper), loss='soft_l1', max_nfev=60 if unique_support else 150)
        K = unpack(opt.x)
        R = cv2.Rodrigues(opt.x[:3])[0]
        t = opt.x[3:6]
        projected = cv2.projectPoints(xyz, opt.x[:3], t, K, None)[0].reshape(-1, 2)
        errors = np.linalg.norm(projected - pixels, axis=1)
        positive = (xyz @ R.T + t)[:, 2] > .1
        inliers = (errors < 3) & positive
        held = errors[check & inliers]
        if len(held) < 4 or np.mean(inliers[check]) < .6 or np.mean(inliers) < .5:
            continue
        if unique_support and (np.mean(inliers[check]) < .8 or np.mean(inliers) < .65):
            continue
        coverage = np.ptp(pixels[inliers], axis=0) / [width, height]
        if min(coverage) < .2:
            continue
        if unique_support and cv2.contourArea(cv2.convexHull(pixels[inliers].astype(np.float32))) / (width * height) < .04:
            continue
        T = np.eye(4)
        T[:3, :3], T[:3, 3] = R.T, -R.T @ t
        fov = math.degrees(2 * math.atan(width / (2 * K[0, 0])))
        uncertainty = pose_uncertainty(xyz[indices], opt.x, K, float(np.sqrt(np.mean(held**2)))) if unique_support else {}
        if unique_support and (uncertainty['position_radius_m'] > .15 or uncertainty['orientation_radius_deg'] > 3.):
            uncertain = True
            continue
        candidates.append(dict(camera_to_world=T.tolist(), hfov_deg=fov, **uncertainty,
            inliers=int(inliers.sum()), heldout_inliers=len(held), heldout_rms_px=float(np.sqrt(np.mean(held**2))),
            coverage=coverage.tolist()))
    if not candidates:
        return {**result, 'refusal': 'pose_uncertainty' if uncertain else 'geometric_verification_failed'}
    candidates.sort(key=lambda c: (-c['inliers'], c['heldout_rms_px']))
    best = candidates[0]
    for other in candidates[1:]:
        distance = np.linalg.norm(np.array(best['camera_to_world'])[:3, 3] - np.array(other['camera_to_world'])[:3, 3])
        relative = np.array(best['camera_to_world'])[:3, :3].T @ np.array(other['camera_to_world'])[:3, :3]
        angle = math.degrees(math.acos(np.clip((np.trace(relative)-1)/2, -1, 1)))
        if other['inliers'] >= .95 * best['inliers'] and other['heldout_rms_px'] <= best['heldout_rms_px'] + .5 and (distance > .2 or angle > 5 or abs(other['hfov_deg']-best['hfov_deg']) > 5):
            return {**result, 'refusal': 'ambiguous_pose_or_focal_length'}
    if known_K is None and min(best['hfov_deg']-lo, hi-best['hfov_deg']) < .5:
        return {**result, 'refusal': 'focal_search_boundary'}
    return {**result, **best, 'confident': True}


def localize(image, reference, known_K=None, fov_range=(35., 110.)):
    xyz, pixels = correspondences(image, reference)
    return solve(xyz, pixels, image.shape[1], image.shape[0], known_K, fov_range)
