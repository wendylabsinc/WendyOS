"""RootSIFT matching against a registered multi-view landmark atlas.

Query pose, depth, camera profile and true FoV are not accepted by this module.
"""
import cv2
import numpy as np
import hashlib
from collections import OrderedDict

from camera_localization import landmarks as baseline_landmarks, solve


def rootsift(descriptors):
    descriptors = np.asarray(descriptors, dtype=np.float32)
    return np.sqrt(descriptors / np.maximum(descriptors.sum(axis=1, keepdims=True), 1e-12))


def landmarks(views):
    # Keep view membership: repeated room corners must not create one pose from
    # mutually inconsistent matches collected across unrelated views.
    result = dict(sift=[], orb=[], cameras=[])
    detector = cv2.ORB_create(nfeatures=2000, edgeThreshold=12, fastThreshold=10)
    for view in views:
        result['cameras'].append((view['K'], view['camera_to_world']))
        xyz, descriptors = baseline_landmarks([view])
        result['sift'].append((xyz, rootsift(descriptors)))
        keys, desc = detector.detectAndCompute(view['image'], None)
        points, kept = [], []
        inverse = np.linalg.inv(view['K'])
        T, depth = view['camera_to_world'], view['depth']
        for key, descriptor in zip(keys, desc if desc is not None else []):
            x, y = key.pt
            ix, iy = round(x), round(y)
            if not (1 <= ix < depth.shape[1]-1 and 1 <= iy < depth.shape[0]-1):
                continue
            patch = depth[iy-1:iy+2, ix-1:ix+2]
            z = float(depth[iy, ix])
            if not np.isfinite(patch).all() or not .1 < z < 40 or np.ptp(patch) > .05*z:
                continue
            points.append(T[:3, :3] @ ((inverse @ [x, y, 1.])*z) + T[:3, 3])
            kept.append(descriptor)
        result['orb'].append((np.array(points).reshape(-1, 3), np.array(kept, dtype=np.uint8).reshape(-1, 32)))
    return result


def correspondences(image, reference, features=None):
    xyz, descriptors = reference
    keys, query = features if features is not None else cv2.SIFT_create(nfeatures=3000).detectAndCompute(image, None)
    if query is None or len(descriptors) < 2:
        return np.empty((0, 3)), np.empty((0, 2))
    binary = query.dtype == np.uint8
    # Array output avoids millions of Python DMatch objects in large atlases.
    distances, indices = cv2.batchDistance(query if binary else rootsift(query), descriptors,
        cv2.CV_32S if binary else cv2.CV_32F,
        normType=cv2.NORM_HAMMING if binary else cv2.NORM_L2, K=min(32, len(descriptors)))
    different = np.sum((xyz[indices]-xyz[indices[:, 0]][:, None, :])**2, axis=2) > .10**2
    rivals = different.argmax(axis=1)
    accepted = np.flatnonzero(different.any(axis=1) & (distances[:, 0] < .80*distances[np.arange(len(query)), rivals]))
    accepted = accepted[np.argsort(distances[accepted, 0], kind='stable')]
    return unique_pairs(xyz[indices[accepted, 0]], np.array([keys[i].pt for i in accepted]).reshape(-1, 2))


def unique_pairs(xyz, pixels, reject_conflicts=False):
    """One observation per image location and physical landmark, in stable order."""
    if not len(xyz):
        return xyz.reshape(-1, 3), pixels.reshape(-1, 2)
    pixel_dist = np.sum((pixels[:, None]-pixels[None, :])**2, axis=2)
    world_dist = np.sum((xyz[:, None]-xyz[None, :])**2, axis=2)
    blocked = np.any((pixel_dist < 9) & (world_dist > .10**2), axis=1) if reject_conflicts else np.zeros(len(xyz), dtype=bool)
    duplicates = (pixel_dist < 9) | (world_dist < .05**2)
    keep = []
    for i in range(len(xyz)):
        if not blocked[i]:
            keep.append(i)
            blocked |= duplicates[i]
    keep = np.asarray(keep, dtype=int)
    keep = keep[np.lexsort((pixels[keep, 0], pixels[keep, 1]))]
    return xyz[keep], pixels[keep]


def epipolar_inliers(source, pixels):
    # OpenCV USAC can throw !model.empty() for degenerate corner arrangements.
    # A failed geometric model supplies no support; do not terminate the batch
    # or fall back to treating all tentative matches as geometric inliers.
    try:
        _, mask = cv2.findFundamentalMat(source, pixels, cv2.USAC_MAGSAC, 1.5, .999, 1000)
    except cv2.error:
        mask = None
    return np.zeros(len(source), dtype=bool) if mask is None else mask.ravel().astype(bool)


def match_hypotheses(image, reference):
    features = dict(sift=cv2.SIFT_create(nfeatures=3000).detectAndCompute(image, None),
                    orb=cv2.ORB_create(nfeatures=2000, edgeThreshold=12, fastThreshold=10).detectAndCompute(image, None))
    hypotheses = []
    for view_index, (sift_view, orb_view) in enumerate(zip(reference['sift'], reference['orb'])):
        a = correspondences(image, sift_view, features['sift'])
        b = correspondences(image, orb_view, features['orb'])
        xyz, pixels = np.concatenate((a[0], b[0])), np.concatenate((a[1], b[1]))
        xyz, pixels = unique_pairs(xyz, pixels, reject_conflicts=True)
        if len(xyz) >= 12:
            K, T = reference['cameras'][view_index]
            camera_points = (xyz-T[:3, 3]) @ T[:3, :3]
            source = camera_points[:, :2]/camera_points[:, 2:3]
            source = source * [K[0, 0], K[1, 1]] + [K[0, 2], K[1, 2]]
            cv2.setRNGSeed(7)
            mask = epipolar_inliers(source, pixels)
            xyz, pixels = xyz[mask], pixels[mask]
        hypotheses.append((xyz, pixels))
    hypotheses.sort(key=lambda pair: -len(pair[0]))
    return hypotheses[:6]


def localize(image, reference, known_K=None, fov_range=(35., 110.)):
    # Cache only image-to-map correspondences, never a solved pose or intrinsics.
    # This keeps paired known/unknown trials independent at the solver boundary.
    cache = reference.setdefault('_query_cache', OrderedDict())
    key = (image.shape, str(image.dtype), hashlib.sha256(image.tobytes()).digest())
    if key not in cache:
        cache[key] = match_hypotheses(image, reference)
        if len(cache) > 64:
            cache.popitem(last=False)
    hypotheses = cache[key]
    candidates = []
    result = dict(confident=False, refusal='insufficient_matches', matches=0, fov_known=known_K is not None)
    for xyz, pixels in hypotheses:
        candidate = solve(xyz, pixels, image.shape[1], image.shape[0], known_K, fov_range, unique_support=True)
        if candidate['matches'] >= result['matches']:
            result = candidate
        if candidate['confident']:
            candidates.append(candidate)
    if candidates:
        candidates.sort(key=lambda c: (-c['inliers'], c['heldout_rms_px']))
        result = candidates[0]
        for rival in candidates[1:]:
            a, b = np.asarray(result['camera_to_world']), np.asarray(rival['camera_to_world'])
            angle = np.degrees(np.arccos(np.clip((np.trace(a[:3, :3].T @ b[:3, :3])-1)/2, -1, 1)))
            if rival['inliers'] >= .8 * result['inliers'] and (np.linalg.norm(a[:3, 3]-b[:3, 3]) > .2 or angle > 5 or abs(result['hfov_deg']-rival['hfov_deg']) > 5):
                result = dict(confident=False, refusal='conflicting_reference_views', matches=result['matches'], fov_known=known_K is not None)
                break
    result['matcher'] = 'multiview-rootsift-orb-v1'
    result['verified_reference_views'] = len(candidates)
    return result
