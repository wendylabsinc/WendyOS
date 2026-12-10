"""On-device matching learned from real scan descriptors, followed by metric PnP.

Labels are proximity in the captured LiDAR map, not surveyed camera ground truth.
Spatial partitions and a boundary guard separate learning from evaluation.
"""
import copy
import ctypes
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import threading
import time
import uuid

import cv2
import numpy as np

from site_archive import SiteArchive


def digest(path):
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def save(path, value):
    path = Path(path)
    temporary = path.with_suffix('.tmp')
    with temporary.open('w') as stream:
        json.dump(value, stream, allow_nan=False, indent=2)
        stream.flush()
        os.fsync(stream.fileno())
    os.replace(temporary, path)


def rootsift(descriptors):
    d = np.asarray(descriptors, dtype=np.float32)
    return np.sqrt(d / np.maximum(d.sum(axis=1, keepdims=True), 1e-12))


def landmark_colors(scan, xyz):
    """RGB appearance associated in the scan's metric frame; NaN means missing."""
    colors = np.full((len(xyz), 3), np.nan, dtype=np.float32)
    if not scan.gaussians:
        return colors
    dtype = np.dtype([('xyz', '<f4', (3,)), ('normal', '<i2', (3,)),
                      ('sigma', '<u2'), ('rgb', 'u1', (3,)), ('padding', 'u1')])
    splats = np.frombuffer(scan.gaussians, dtype=dtype)
    index = cv2.flann_Index(np.ascontiguousarray(splats['xyz']), dict(algorithm=1, trees=4))
    ids, distance = index.knnSearch(np.ascontiguousarray(xyz, dtype=np.float32), 1, params=dict(checks=64))
    found = distance[:, 0] <= .08**2
    colors[found] = splats['rgb'][ids[found, 0]] / 255.
    return colors


def image_colors(rgb, keys):
    colors = []
    h, w = rgb.shape[:2]
    for key in keys:
        x, y = (int(round(v)) for v in key.pt)
        radius = int(np.clip(key.size/4, 2, 12))
        patch = rgb[max(0, y-radius):min(h, y+radius+1), max(0, x-radius):min(w, x+radius+1)]
        colors.append(np.median(patch.reshape(-1, 3), axis=0)/255. if patch.size else [np.nan]*3)
    return np.asarray(colors, dtype=np.float32).reshape(-1, 3)


def color_features(features, pairs, query, reference):
    q, r = query[pairs[:, 0]], reference[pairs[:, 1]]
    valid = np.isfinite(q).all(axis=1) & np.isfinite(r).all(axis=1)
    q, r = np.nan_to_num(q), np.nan_to_num(r)
    # Chromaticity tolerates common exposure changes; brightness remains a
    # separate weak cue. Missing color is explicit, never interpreted as black.
    chroma = np.linalg.norm(q/np.maximum(q.sum(axis=1, keepdims=True), .03) -
                            r/np.maximum(r.sum(axis=1, keepdims=True), .03), axis=1)
    brightness = np.abs(np.log((q.mean(axis=1)+.03)/(r.mean(axis=1)+.03)))
    return np.column_stack((features, np.where(valid, chroma, 0), np.where(valid, brightness, 0), valid))


def partitions(xyz):
    cells = np.floor(xyz / .8).astype(np.int64)
    fraction = xyz - cells * .8
    interior = ((fraction > .12) & (fraction < .68)).all(axis=1)
    hashes = (cells[:, 0]*73856093 ^ cells[:, 1]*19349663 ^ cells[:, 2]*83492791) % 10
    return np.where(hashes < 6, 0, np.where(hashes < 8, 1, 2)), interior, cells


def matcher(reference):
    result = cv2.FlannBasedMatcher(dict(algorithm=1, trees=5), dict(checks=96))
    result.add([np.ascontiguousarray(reference, dtype=np.float32)])
    result.train()
    return result


def candidates(query, reference, xyz, index):
    """Image features only; XYZ distinguishes repeated observations of one point."""
    rows, pairs = [], []
    for i, neighbors in enumerate(index.knnMatch(query, k=min(12, len(reference)))):
        # Include the top three alternatives for a learned correspondence scorer.
        for rank, match in enumerate(neighbors[:3]):
            other = next((v for v in neighbors if np.linalg.norm(xyz[v.trainIdx]-xyz[match.trainIdx]) >= .08), None)
            if other is None:
                continue
            delta = np.abs(query[i]-reference[match.trainIdx])
            rows.append([match.distance, match.distance/max(other.distance, 1e-6),
                         rank, float(delta.max()), float(delta.std())])
            pairs.append((i, match.trainIdx))
    return np.asarray(rows, dtype=np.float64).reshape(-1, 5), np.asarray(pairs, dtype=int).reshape(-1, 2)


def probability(model, features):
    values = (features - np.asarray(model['mean'])) / np.asarray(model['std'])
    return 1 / (1 + np.exp(-np.clip(values @ np.asarray(model['weights']) + model['bias'], -40, 40)))


def nominal_lens(profile, width, height):
    """Use a source-bound stock lens only at its advertised aspect ratio."""
    try:
        fov = float(profile['nominal_horizontal_fov_deg'])
        pw, ph = int(profile['width']), int(profile['height'])
        if not math.isfinite(fov) or not 20 <= fov <= 150 or min(pw, ph, width, height) <= 0:
            return None
        if abs(width/height-pw/ph) > .005:
            return None
        f = width/(2*math.tan(math.radians(fov)/2))
        return np.ascontiguousarray([f, f, width/2, height/2, 0, 0, 0, 0, 0], dtype=np.float64)
    except (TypeError, ValueError, KeyError, OverflowError):
        return None


def camera_lens(profile, width, height):
    if not profile or not profile.get('measured_calibration'):
        return nominal_lens(profile, width, height), False
    try:
        pw, ph = profile['width'], profile['height']
        k = np.array(profile['intrinsics'] + profile['distortion'], dtype=np.float64)
        if k.shape != (9,) or not np.isfinite(k).all() or min(pw, ph, *k[:2]) <= 0 or abs(width/height-pw/ph) > .005:
            return None, False
        k[:4] *= [width/pw, height/ph, width/pw, height/ph]
        return np.ascontiguousarray(k), True
    except (TypeError, ValueError, KeyError, ZeroDivisionError):
        return None, False


def metrics(y, scores, threshold):
    chosen = scores >= threshold
    correct = int((chosen & (y == 1)).sum())
    return dict(samples=len(y), positives=int(y.sum()), accepted=int(chosen.sum()), correct=correct,
                precision=correct/max(1, int(chosen.sum())), recall=correct/max(1, int(y.sum())))


def fit_scan(archive, directory):
    if os.environ.get('HOUSE_ON_DEVICE') != '1' or platform.system() != 'Linux':
        raise ValueError('Camera training must run inside the deployed Wendy app on Linux')
    started = time.monotonic()
    cv2.setNumThreads(2)
    cv2.setRNGSeed(731)
    scan = SiteArchive.read(archive)
    landmarks = np.frombuffer(scan.landmarks, dtype='<f4').reshape(-1, 131)
    xyz, desc = landmarks[:, :3], rootsift(landmarks[:, 3:])
    colors = landmark_colors(scan, xyz)
    splits, interior, cells = partitions(xyz)
    datasets, counts = [], {}
    for split, name in enumerate(('train', 'validation', 'test')):
        ids = np.flatnonzero((splits == split) & interior)
        np.random.default_rng(731+split).shuffle(ids)
        reference_ids, query_ids = ids[::2], ids[1::2]
        if min(len(reference_ids), len(query_ids)) < 32:
            raise ValueError('Too few spatially separate landmarks for training and held-out testing')
        features, pairs = candidates(desc[query_ids], desc[reference_ids], xyz[reference_ids], matcher(desc[reference_ids]))
        if scan.gaussians:
            features = color_features(features, pairs, colors[query_ids], colors[reference_ids])
        distance = np.linalg.norm(xyz[query_ids[pairs[:, 0]]] - xyz[reference_ids[pairs[:, 1]]], axis=1)
        keep = (distance <= .08) | (distance >= .25)
        features, labels = features[keep], (distance[keep] <= .08).astype(float)
        if labels.sum() < 20:
            raise ValueError('Too few repeated real observations in the '+name+' partition')
        datasets.append((features, labels))
        counts[name] = dict(landmarks=len(ids), spatial_cells=len(np.unique(cells[ids], axis=0)), pairs=len(labels), positives=int(labels.sum()))
    variants = []
    for dimension in ([5, 8] if scan.gaussians else [5]):
        x, y = datasets[0]; x = x[:, :dimension]
        mean, std = x.mean(axis=0), np.maximum(x.std(axis=0), .001)
        z = (x-mean)/std
        weights, bias = np.zeros(dimension), 0.
        # Class balance affects fitting only. Validation uses natural prevalence.
        balance = np.where(y == 1, .5/y.mean(), .5/(1-y.mean()))
        for _ in range(800):
            p = 1/(1+np.exp(-np.clip(z@weights+bias, -40, 40)))
            error = (p-y)*balance
            weights -= .05 * (z.T@error/len(y) + .002*weights)
            bias -= .05 * error.mean()
        candidate = dict(schema='wendy.real-landmark-matcher.v2', mean=mean.tolist(), std=std.tolist(),
                         weights=weights.tolist(), bias=float(bias), archive_sha256=scan.archive_sha256,
                         uses_gaussian_color=dimension == 8)
        vx, vy = datasets[1]
        vp = probability(candidate, vx[:, :dimension])
        thresholds = [(metrics(vy, vp, t), float(t)) for t in np.linspace(.05, .995, 190)]
        feasible = [(m, t) for m, t in thresholds if m['precision'] >= .9 and m['accepted'] >= 20]
        if feasible:
            validation, threshold = max(feasible, key=lambda item: (item[0]['recall'], item[0]['precision']))
            candidate['threshold'] = threshold
            tx, ty = datasets[2]
            variants.append((candidate, validation, metrics(ty, probability(candidate, tx[:, :dimension]), threshold)))
    if not variants:
        raise ValueError('Learned matches did not reach 90% validation precision with 20 accepted pairs')
    # Select on validation only. Test outcomes never choose the model.
    model, validation, held_out = max(variants, key=lambda item: (item[1]['recall'], item[1]['precision']))
    threshold = model['threshold']
    tx, ty = datasets[2]
    report = dict(schema='wendy.real-landmark-training.v2', source='captured LiDAR landmarks, SIFT descriptors and Gaussian RGB' if model['uses_gaussian_color'] else 'captured LiDAR landmarks and SIFT descriptors',
                  gaussian_data=bool(scan.gaussians), gaussian_splats=len(scan.gaussians)//24,
                  gaussian_data_used=model['uses_gaussian_color'], color_landmarks=int(np.isfinite(colors).all(axis=1).sum()),
                  variants=[dict(gaussian_color=m['uses_gaussian_color'], validation=v, held_out=t) for m,v,t in variants],
                  on_device=True, machine=platform.machine(), host=platform.node(),
                  archive_sha256=scan.archive_sha256, landmarks=len(xyz), partitions=counts,
                  validation=validation, held_out=held_out, threshold=threshold,
                  baseline_held_out=metrics(ty, -tx[:, 1], -.75),
                  split='0.8 m spatial cells; 0.12 m boundary guard; disjoint query/reference rows in each partition',
                  label='positive within 0.08 m; negative beyond 0.25 m in the captured map; intermediate distances excluded',
                  elapsed_seconds=time.monotonic()-started,
                  limitations='Correspondence precision on this scan, using captured scan color where selected. Live-camera position accuracy and camera-to-scan color consistency have not been measured. No original RGB keyframes are exported.')
    # A failed test is retained; it never replaces the last active model.
    report['passed'] = held_out['precision'] >= .85 and held_out['accepted'] >= 20
    save(directory/'model.json', model)
    report['model_sha256'] = digest(directory/'model.json')
    save(directory/'report.json', report)
    return model, report


class Training:
    def __init__(self, archive, directory):
        self.archive, self.directory = Path(archive), Path(directory)
        self.directory.mkdir(parents=True, exist_ok=True)
        self.lock = threading.Lock()
        self.state = dict(state='not_trained')
        self.model = None
        self.model_sha256 = None
        self.worker = None
        active = self.directory/'active.json'
        if active.is_file():
            try:
                record = json.loads(active.read_text())
                folder = self.directory/record['id']
                if folder.parent != self.directory or digest(folder/'model.json') != record['sha256']:
                    raise ValueError('Invalid active matcher')
                model = json.loads((folder/'model.json').read_text())
                if model['archive_sha256'] != digest(self.archive):
                    raise ValueError('Active matcher belongs to a different scan')
                self.model = model
                self.model_sha256 = record['sha256']
                self.state = dict(state='completed', id=record['id'], report=json.loads((folder/'report.json').read_text()))
            except (OSError, ValueError, KeyError) as error:
                self.state = dict(state='failed', error=str(error))
        # An interrupted run is kept, never silently reported as completed.
        for path in self.directory.glob('*/status.json'):
            status = json.loads(path.read_text())
            if status.get('state') == 'running':
                status.update(state='interrupted', error='App restarted during training; previous active model retained')
                save(path, status)

    def snapshot(self):
        with self.lock:
            return copy.deepcopy(self.state)

    def submit(self):
        with self.lock:
            if self.worker and self.worker.is_alive():
                raise ValueError('Camera training is already running on this device')
            if len(list(self.directory.glob('*/status.json'))) >= 50:
                raise ValueError('Training history limit reached; retained runs need archiving')
            identity = uuid.uuid4().hex
            folder = self.directory/identity
            folder.mkdir()
            self.state = dict(state='running', id=identity, started_at=time.time(), on_device=True)
            save(folder/'status.json', self.state)
            initial = dict(self.state)
            self.worker = threading.Thread(target=self._run, args=(folder, identity), daemon=True, name='real-landmark-training')
            self.worker.start()
            return initial

    def _run(self, folder, identity):
        try:
            model, report = fit_scan(self.archive, folder)
            if not report['passed']:
                raise ValueError('Held-out test failed; model and report retained without activation')
            with self.lock:
                save(self.directory/'active.json', dict(id=identity, sha256=report['model_sha256']))
                self.model = model
                self.model_sha256 = report['model_sha256']
                self.state = dict(state='completed', id=identity, report=report)
                save(folder/'status.json', self.state)
        except Exception as error:
            with self.lock:
                self.state = dict(state='failed', id=identity, error=str(error))
                save(folder/'status.json', self.state)


class Solution(ctypes.Structure):
    _fields_ = [(n, ctypes.c_int32) for n in ('success', 'reason', 'matches', 'inliers', 'fitted_lens')] + [
        (n, ctypes.c_double) for n in ('fx', 'fy', 'cx', 'cy')] + [('distortion', ctypes.c_double*5),
        ('rms', ctypes.c_double), ('world_from_camera', ctypes.c_double*16)]


REASONS = {1:'Too few distinctive landmark matches.', 2:'Too few matches agree on camera geometry.',
           3:'Matches cover too little of the image.', 4:'Camera lens fit failed.',
           5:'Pose did not pass held-out geometry checks.', 6:'Geometry solver failed.',
           7:'Matches lack depth variation to estimate the lens.', 8:'Camera distance remains ambiguous.',
           9:'Camera position is too sensitive to lens uncertainty.'}


class LandmarkLocalizer:
    def __init__(self, archive, training, floor, lens_profile=None):
        cv2.setNumThreads(2)
        scan = SiteArchive.read(archive)
        lm = np.frombuffer(scan.landmarks, dtype='<f4').reshape(-1, 131)
        self.xyz, self.desc = lm[:, :3], rootsift(lm[:, 3:])
        self.colors = landmark_colors(scan, self.xyz)
        self.index = matcher(self.desc)
        self.sift = cv2.SIFT_create(1800)
        self.training, self.floor, self.frame = training, floor, scan.summary()['coordinate_frame']
        self.lens_profile = lens_profile
        lib = ctypes.CDLL('/opt/libhouse-localization.so')
        self.solve = lib.WSSolveCameraEstimated
        array = np.ctypeslib.ndpointer(dtype=np.float64, flags='C_CONTIGUOUS')
        self.solve.argtypes = [array, array, ctypes.c_int32, ctypes.c_int32, ctypes.c_int32]
        self.solve.restype = Solution
        self.solve_nominal = lib.HouseSolveWithNominalLens
        self.solve_known = lib.WSSolveCamera
        for solver in (self.solve_nominal, self.solve_known):
            solver.argtypes = self.solve.argtypes + [array]
            solver.restype = Solution

    def infer(self, rgb):
        started = time.monotonic()
        result = dict(origin='live', method='learned_real_landmarks_pnp', status='uncertain', pose=None,
                      candidate_pose=None, calibration_verified=False, confidence=0., frame=self.frame,
                      pose_kind='x_y_yaw_with_estimated_height', keypoints=0, matches=0, inliers=0,
                      reason='Train the real-landmark matcher on this device first.', latency_ms=0.)
        with self.training.lock:
            model = self.training.model
            model_sha256 = self.training.model_sha256
        if model is None:
            return result
        result['model_sha256'] = model_sha256
        gray = cv2.cvtColor(rgb, cv2.COLOR_RGB2GRAY)
        keys, descriptors = self.sift.detectAndCompute(gray, None)
        result['keypoints'] = len(keys)
        if descriptors is None or len(keys) < 8:
            result.update(reason='Too little image detail for landmark matching.', latency_ms=(time.monotonic()-started)*1000)
            return result
        features, pairs = candidates(rootsift(descriptors), self.desc, self.xyz, self.index)
        result['gaussian_color_used'] = model.get('uses_gaussian_color', False)
        if model.get('uses_gaussian_color'):
            features = color_features(features, pairs, image_colors(rgb, keys), self.colors)
        scores = probability(model, features)
        selected, pixels, points = [], [], []
        for i in np.argsort(-scores):
            if scores[i] < model['threshold']:
                break
            q, r = pairs[i]
            pixel, point = np.asarray(keys[q].pt), self.xyz[r]
            if any(np.linalg.norm(pixel-p)<2 for p in pixels) or any(np.linalg.norm(point-p)<.03 for p in points):
                continue
            selected.append(i); pixels.append(pixel); points.append(point)
            if len(selected) == 1800:
                break
        result['matches'] = len(selected)
        result['reason'] = REASONS[1]
        if len(selected) >= 8:
            h, w = gray.shape
            lens, measured = camera_lens(self.lens_profile, w, h)
            arguments = (np.ascontiguousarray(points, dtype=np.float64), np.ascontiguousarray(pixels, dtype=np.float64), len(points), w, h)
            if lens is not None and measured:
                solved = self.solve_known(*arguments, lens)
                result.update(lens_source='measured_checkerboard', calibration_verified=True)
            elif lens is not None:
                solved = self.solve_nominal(*arguments, lens)
                result.update(lens_source='sensorlink_stock_nominal', nominal_horizontal_fov_deg=float(self.lens_profile['nominal_horizontal_fov_deg']),
                              lens_assumptions='Centered principal point, square pixels and zero distortion; not measured calibration')
            else:
                solved = self.solve(*arguments)
                result['lens_source'] = 'estimated_from_matches'
            result.update(inliers=solved.inliers, reason=REASONS.get(solved.reason, 'Geometry not verified.'),
                          solver_reason=solved.reason, reprojection_rms_px=solved.rms if math.isfinite(solved.rms) else None)
            result.update(confidence=solved.inliers/max(1,len(selected)), confidence_kind='geometric_inlier_fraction_not_pose_probability')
            if solved.success or (solved.reason == 8 and solved.fitted_lens == 2):
                transform = np.array(solved.world_from_camera).reshape(4,4,order='F')
                position, forward = transform[:3,3], transform[:3,2]
                # The imported mesh uses X,-Z,Y; height is relative to its floor.
                pose = [float(position[0]), float(-position[2]), math.atan2(-forward[2], forward[0])]
                result.update(candidate_pose=pose, height_m=float(position[1]-self.floor),
                              world_from_camera=transform.tolist(), focal_px=solved.fx,
                              reason=('Pose from real landmarks and measured lens.' if measured else 'Approximate pose from real landmarks and nominal stock lens.' if lens is not None else 'Approximate pose from real landmarks; lens estimated from this view.') if solved.success else REASONS[8])
                if solved.success:
                    result.update(status='estimated', pose=pose)
        # No model probability is presented as probability of a correct 3D pose.
        result['latency_ms'] = (time.monotonic()-started)*1000
        return result
