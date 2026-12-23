"""Display-only placement of Go2's LiDAR map on an imported site plan.

Go2's accumulated tall surfaces are matched against the plan's walls, doors and
windows. A placement is shown only when the best fit clearly beats every other
position; otherwise the state is ``unsure`` and no pose is reported. A mapper
restart (scan counter going backwards) discards the placement.

This is an operator aid. It is not a measured ``wendy.slam-site-registration``:
it never supplies a map epoch, occupancy, route, or navigation readiness, and
it issues no robot commands.
"""
import json
import math
import threading
import time
from pathlib import Path

import numpy as np
from PIL import Image, ImageDraw, ImageFilter

RES, N = .04, 640
SIGMA = .08
# A fresh standing-still map has about 400 tall cells. Thinned copies of a parked map
# placed within 0.1 m or stayed unsure down to 250 cells; the score and margin do the gating.
MIN_TALL, MIN_SCORE, MIN_MARGIN, LOST_SCORE = 250, .18, .04, .12
# Once placed, the placement is sticky. A turn or a step changes what the LiDAR sees, and
# re-fitting on every change slid the placement under a route that was being driven.
QUIET_S = 8.           # no correction while Go2 is moving, or for this long after it stops
MOVED_M, MOVED_RAD = .03, math.radians(2)
REFINE_GAIN = .03      # a correction must improve the wall fit by this much to be taken
STRUCTURE = ('Wall', 'Door', 'Window')


def rotation(yaw):
    c, s = math.cos(yaw), math.sin(yaw)
    return np.array([[c, -s], [s, c]])


def to_site(points, transform):
    """Go2 SLAM XY (N, 2) to site X / -Z."""
    points = np.asarray(points, dtype=float).reshape(-1, 2)
    return points @ rotation(transform['yaw_rad']).T + transform['translation_xy_m']


def allows_anchor(transform, anchor):
    aligned = to_site([anchor['odom_xy']], transform)[0]
    yaw_delta = math.remainder(transform['yaw_rad'] + anchor['odom_yaw'] - anchor['site_yaw'], 2*math.pi)
    return math.dist(aligned, anchor['site_xy']) <= anchor['margin_m'] and abs(yaw_delta) <= anchor['yaw_margin']


class WallField:
    """Distance to the nearest plan wall, truncated at 0.4 m, on a 4 cm grid."""

    def __init__(self, preview, extra_doors=(), dismissed=()):
        rng = np.random.default_rng(0)
        # Spots an operator ruled out as doors (a pillar, say): never suggested again.
        self.dismissed = [np.mean([d['a'], d['b']], axis=0) for d in dismissed]
        samples = []
        for mesh in preview['meshes']:
            if not str(mesh.get('category', '')).startswith(STRUCTURE):
                continue
            vertices = np.asarray(mesh['vertices'], dtype=float)
            for triangle in mesh['triangles']:
                p = vertices[triangle]
                area = np.linalg.norm(np.cross(p[1]-p[0], p[2]-p[0])) / 2
                u = rng.random((max(1, int(area/.001)), 2)); fold = u.sum(1) > 1; u[fold] = 1-u[fold]
                samples.append((p[0] + u[:, :1]*(p[1]-p[0]) + u[:, 1:]*(p[2]-p[0]))[:, :2])
        if not samples:
            raise ValueError('site_has_no_walls')
        walls = np.vstack(samples)
        centre = (walls.min(0) + walls.max(0)) / 2
        if np.any(walls.max(0) - walls.min(0) > N*RES - 4):
            raise ValueError('site_too_large')
        self.origin = centre - N*RES/2
        occupied = np.zeros((N, N), bool)
        cells = np.floor((walls - self.origin) / RES).astype(int)
        occupied[cells[:, 0], cells[:, 1]] = True
        self.occupied = occupied
        self.build_distance()
        # Free-space evidence: where LiDAR returns and Go2's own path may be.
        floor = Image.new('L', (N, N)); walls_only = Image.new('L', (N, N)); doors = Image.new('L', (N, N))
        self.doors = []
        for mesh in preview['meshes']:
            category = str(mesh.get('category', ''))
            vertices = np.asarray(mesh['vertices'], dtype=float)
            if category.startswith('Door'):
                # A door is a vertical panel: its plan footprint is the longest horizontal edge.
                xy = vertices[:, :2]; spread = np.linalg.norm(xy[:, None]-xy[None], axis=2)
                i, j = np.unravel_index(spread.argmax(), spread.shape)
                self.doors.append({'id': str(mesh.get('id', len(self.doors))), 'name': str(mesh.get('name', 'Door')),
                                   'a': xy[i].round(3).tolist(), 'b': xy[j].round(3).tolist(), 'width_m': float(spread[i, j])})
                ImageDraw.Draw(doors).line([tuple((xy[i]-self.origin)/RES), tuple((xy[j]-self.origin)/RES)], fill=len(self.doors), width=13)
                continue
            target = floor if category == 'Floor' else walls_only if category.startswith('Wall') else None
            if target is None:
                continue
            for triangle in mesh['triangles']:
                ImageDraw.Draw(target).polygon([tuple((vertices[i, :2]-self.origin)/RES) for i in triangle], fill=255, outline=255)
        # Operator-confirmed doorways the scan did not capture. Kept beside the scan; the scan is never edited.
        for extra in extra_doors:
            a, b = np.asarray(extra['a'], dtype=float), np.asarray(extra['b'], dtype=float)
            self.doors.append({'id': str(extra.get('id', 'confirmed-%d' % len(self.doors))), 'name': str(extra.get('name', 'Confirmed doorway')),
                               'a': a.round(3).tolist(), 'b': b.round(3).tolist(), 'width_m': float(np.linalg.norm(b-a)), 'confirmed_by_operator': True})
            ImageDraw.Draw(doors).line([tuple((a-self.origin)/RES), tuple((b-self.origin)/RES)], fill=len(self.doors), width=13)
        self.has_floor = floor.getbbox() is not None
        self.floor = np.asarray(floor.filter(ImageFilter.MaxFilter(11))).T > 0   # plan floor grown by 0.2 m
        self.door_label = np.asarray(doors).T.astype(int)                          # 0, or door number: a doorway may be open
        # Walls block sight and travel, except where the plan has a door.
        self.solid = (np.asarray(walls_only.filter(ImageFilter.MaxFilter(3))).T > 0) & (self.door_label == 0)

    def sight(self, source, transform, viewpoints=12, targets=1500):
        """Which LiDAR cells Go2 could have seen from its own path, and through which doors.

        Returns (seen fraction, {door number: rays through it}). A cell is seen when
        some point on Go2's path has a line to it that crosses no wall. Lines may pass
        through doorways: LiDAR beyond an open door supports the placement there.
        """
        path = np.vstack([source['trajectory'], [source['pose'][:2]]])
        path = to_site(path[np.linspace(0, len(path)-1, min(viewpoints, len(path))).astype(int)], transform)
        cells = np.vstack([source['tall'], source['low']])
        cells = to_site(cells[::max(1, -(-len(cells)//targets))], transform)
        seen = np.zeros(len(cells), bool); through = {}
        crossing = np.full((len(cells), 2), np.nan); crossings = np.full(len(cells), 99)
        for origin in path:
            ray = cells - origin; length = np.linalg.norm(ray, axis=1)
            steps = np.arange(0., 12., RES)[None, :, None]                                 # metres along each ray
            points = origin + ray[:, None, :] / np.maximum(length, 1e-6)[:, None, None] * steps
            active = steps[..., 0] < (length - .3)[:, None]                                # stop short of the surface itself
            index = np.clip(np.floor((points - self.origin) / RES).astype(int), 0, N-1)
            hit = self.solid[index[..., 0], index[..., 1]] & active
            clear = ~hit.any(1)
            runs = (hit[:, 1:] & ~hit[:, :-1]).sum(1) + hit[:, 0]                          # separate walls on this ray
            fewer = runs < crossings
            crossing[fewer] = points[np.arange(len(cells)), hit.argmax(1)][fewer]; crossings[fewer] = runs[fewer]
            labels = np.where(active, self.door_label[index[..., 0], index[..., 1]], 0)
            for number in np.unique(labels[clear & ~seen]):
                if number:
                    through[int(number)] = through.get(int(number), 0) + int(((labels == number).any(1) & clear & ~seen).sum())
            seen |= clear
        self.last_crossings = crossing[~seen & (crossings == 1)]
        return float(seen.mean()) if len(cells) else 1., through

    def suggested_openings(self, source, transform):
        """Door-width places where LiDAR passes through one plan wall: possible open doors the scan lacks.

        Suggestions only. Any placement, right or wrong, produces some, so they are
        never evidence for the placement until an operator confirms them as doors.
        """
        self.sight(source, transform)
        points = self.last_crossings
        if not len(points):
            return []
        keys = np.floor(points / .25).astype(int)
        unique, inverse = np.unique(keys, axis=0, return_inverse=True)
        lookup = {tuple(k): i for i, k in enumerate(unique)}; group = -np.ones(len(unique), int); groups = 0
        for i in range(len(unique)):
            if group[i] >= 0:
                continue
            stack = [i]; group[i] = groups
            while stack:
                x, y = unique[stack.pop()]
                for dx in (-1, 0, 1):
                    for dy in (-1, 0, 1):
                        k = lookup.get((x+dx, y+dy))
                        if k is not None and group[k] < 0:
                            group[k] = groups; stack.append(k)
            groups += 1
        found = []
        for number in range(groups):
            members = points[group[inverse.ravel()] == number]
            if len(members) < 25:
                continue
            centre = members.mean(0); axis = np.linalg.svd(members-centre)[2][0]; along = (members-centre) @ axis
            a, b = centre + axis*along.min(), centre + axis*along.max(); width = float(along.max()-along.min())
            if .5 <= width <= 1.8 and all(np.linalg.norm(centre-d) > .6 for d in self.dismissed):
                found.append({'a': a.round(2).tolist(), 'b': b.round(2).tolist(), 'width_m': round(width, 2), 'rays_through': int(len(members))})
        return sorted(found, key=lambda row: -row['rays_through'])

    def door_states(self, source, transform):
        """open: LiDAR or Go2 itself passed through. closed: LiDAR returns along the door. Else unknown."""
        _, through = self.sight(source, transform)
        tall = to_site(source['tall'], transform)
        path = self.door_label[tuple(np.clip(np.floor((to_site(np.vstack([source['trajectory'], [source['pose'][:2]]]), transform)-self.origin)/RES).astype(int), 0, N-1).T)]
        states = []
        for number, door in enumerate(self.doors, 1):
            a, b = np.asarray(door['a']), np.asarray(door['b']); along = (b-a) / max(door['width_m'], .1)
            t = (tall-a) @ along; off = np.abs((tall-a) @ [-along[1], along[0]])
            inner = (t > .15*door['width_m']) & (t < .85*door['width_m']) & (off < .12)         # on the leaf, not the jambs
            rays, hits, walked = through.get(number, 0), int(inner.sum()), bool((path == number).any())
            covered = len(np.unique(np.floor(t[inner]/.08))) * .08 / max(.7*door['width_m'], .1)
            state = 'open' if walked or (rays >= 8 and rays >= 3*hits) else 'closed' if covered >= .6 and rays < 3 else 'unknown'
            states.append({**door, 'state': state, 'rays_through': rays, 'lidar_on_door': hits, 'go2_walked_through': walked})
        return states

    def build_distance(self):
        self.distance = np.full((N, N), 2.)
        reach = 10
        for dx in range(-reach, reach+1):
            for dy in range(-reach, reach+1):
                d = math.hypot(dx, dy) * RES
                if d <= reach*RES:
                    shifted = np.roll(np.roll(self.occupied, dx, 0), dy, 1)
                    self.distance[shifted & (self.distance > d)] = d
        self.spectrum = np.fft.rfft2(np.exp(-.5*(self.distance/SIGMA)**2))

    def reinforce(self, site_points):
        """Add walls a robot has repeatedly seen itself to the plan walls it is matched against."""
        cells = np.floor((np.asarray(site_points, dtype=float).reshape(-1, 2) - self.origin) / RES).astype(int)
        cells = cells[((cells >= 0) & (cells < N)).all(1)]
        if len(cells):
            self.occupied[cells[:, 0], cells[:, 1]] = True
            self.build_distance()
        return len(cells)

    def distances(self, site_points):
        cells = np.floor((site_points - self.origin) / RES).astype(int)
        inside = ((cells >= 0) & (cells < N)).all(1)
        result = np.full(len(site_points), 2.)
        result[inside] = self.distance[cells[inside, 0], cells[inside, 1]]
        return result

    def score(self, tall, transform):
        return float(np.mean(np.exp(-.5*(self.distances(to_site(tall, transform))/SIGMA)**2)))

    def lookup(self, mask, site_points):
        cells = np.floor((site_points - self.origin) / RES).astype(int)
        inside = ((cells >= 0) & (cells < N)).all(1)
        result = np.zeros(len(site_points), bool)
        result[inside] = mask[cells[inside, 0], cells[inside, 1]]
        return result

    def quality(self, source, transform):
        """Wall fit, discounted when LiDAR lands outside the plan; zero if Go2's path crosses a wall."""
        fit = self.score(source['tall'], transform)
        path = to_site(np.vstack([source['trajectory'], [source['pose'][:2]]]), transform)
        if self.lookup(self.solid, path).mean() > .02:
            return 0.
        if not self.has_floor:
            return fit
        seen = to_site(np.vstack([source['tall'], source['low']]), transform)
        if not self.lookup(self.floor, path).all():
            return 0.
        # LiDAR that Go2 could only have seen through a wall counts against the placement;
        # LiDAR seen through a doorway does not.
        visible, _ = self.sight(source, transform)
        return fit * float(self.lookup(self.floor, seen).mean())**2 * visible

    def refine(self, tall, transform, gentle=False):
        """Best fit near a placement. ``gentle`` searches only +-1 degree and +-0.12 m: a correction, not a move."""
        best = (-1., transform['yaw_rad'], *transform['translation_xy_m'])
        for span, yaw_step, step in ((math.radians(6), math.radians(1), .08), (math.radians(1), math.radians(.25), .02))[1 if gentle else 0:]:
            _, yaw0, x0, y0 = best
            for yaw in np.arange(yaw0-span, yaw0+span+1e-9, yaw_step):
                turned = tall @ rotation(yaw).T
                for dx in np.arange(-6*step, 6*step+1e-9, step):
                    for dy in np.arange(-6*step, 6*step+1e-9, step):
                        value = float(np.mean(np.exp(-.5*(self.distances(turned + [x0+dx, y0+dy])/SIGMA)**2)))
                        if value > best[0]:
                            best = (value, float(yaw), float(x0+dx), float(y0+dy))
        return {'yaw_rad': math.atan2(math.sin(best[1]), math.cos(best[1])), 'translation_xy_m': [best[2], best[3]]}

    def locate_candidates(self, source):
        """Every distinct refined heading and position, sorted best-first as [(quality, transform), ...]."""
        tall = source['tall']; candidates = []
        anchor = source.get('site_anchor')
        if anchor:
            lattice = self.origin[:, None, None] + np.indices((N, N)) * RES
        for degrees in range(0, 360, 2):
            yaw = math.radians(degrees)
            if anchor and abs(math.remainder(yaw + anchor['odom_yaw'] - anchor['site_yaw'], 2*math.pi)) > anchor['yaw_margin']:
                continue
            cells = np.rint((tall @ rotation(yaw).T) / RES).astype(int) % N
            grid = np.zeros((N, N)); np.add.at(grid, (cells[:, 0], cells[:, 1]), 1)
            correlation = np.fft.irfft2(self.spectrum * np.conj(np.fft.rfft2(grid)), s=(N, N)) / len(tall)
            if anchor:
                offset = np.asarray(anchor['site_xy']) - rotation(yaw) @ anchor['odom_xy']
                correlation[np.sum((lattice - offset[:, None, None]) ** 2, axis=0) > anchor['margin_m'] ** 2] = -1
            for _ in range(2):
                i = np.unravel_index(correlation.argmax(), correlation.shape)
                if anchor and correlation[i] < 0:
                    break
                candidates.append((float(correlation[i]), yaw, float(self.origin[0]+i[0]*RES), float(self.origin[1]+i[1]*RES)))
                rows = np.arange(i[0]-12, i[0]+13) % N; columns = np.arange(i[1]-12, i[1]+13) % N
                correlation[np.ix_(rows, columns)] = -1
        candidates.sort(reverse=True)
        distinct = []
        for c in candidates:
            if all(math.hypot(c[2]-d[2], c[3]-d[3]) > .6 or abs(math.atan2(math.sin(c[1]-d[1]), math.cos(c[1]-d[1]))) > math.radians(12) for d in distinct):
                distinct.append(c)
            if len(distinct) == 16:
                break
        # Refine every rival before ranking, so the margin compares like with like.
        ranked = []
        for c in distinct:
            transform = self.refine(tall, {'yaw_rad': c[1], 'translation_xy_m': [c[2], c[3]]})
            if anchor and not allows_anchor(transform, anchor):
                continue
            ranked.append((self.quality(source, transform), transform))
        ranked.sort(key=lambda row: row[0], reverse=True)
        # Different starting guesses often refine to the same place. That is one
        # answer found twice, not a rival, so only placements elsewhere count.
        def elsewhere(a, b):
            dx, dy = np.subtract(a['translation_xy_m'], b['translation_xy_m'])
            turn = abs(math.atan2(math.sin(a['yaw_rad']-b['yaw_rad']), math.cos(a['yaw_rad']-b['yaw_rad'])))
            # Compare where Go2's map origin region lands, not just the offsets: a small turn moves far points a lot.
            return math.hypot(dx, dy) > .5 or turn > math.radians(10)
        unique = []
        for quality, transform in ranked:
            if all(elsewhere(transform, kept) for _, kept in unique):
                unique.append((quality, transform))
        return unique

    def locate(self, source):
        """Every heading and position. Returns transform, its quality, and the best quality elsewhere."""
        ranked = self.locate_candidates(source)
        if not ranked:
            return {'yaw_rad': 0., 'translation_xy_m': [0., 0.]}, 0., 0.
        return ranked[0][1], ranked[0][0], (ranked[1][0] if len(ranked) > 1 else 0.)


class Go2Localization:
    def __init__(self, preview, fetch, state_path=None, clock=time.time, fetch_pose=None, doors_path=None,
                 anchored_limits=None):
        self.identity = {k: preview[k] for k in ('site_id', 'model_revision', 'model_sha256')}
        extra = []; dismissed = []
        if doors_path and Path(doors_path).is_file():
            saved = json.loads(Path(doors_path).read_text())
            if saved.get('schema') == 'wendy.site-doorways.v1' and all(saved.get(k) == v for k, v in self.identity.items()):
                extra = saved.get('doorways', [])[:32]; dismissed = saved.get('dismissed', [])[:32]
        self.field = WallField(preview, extra, dismissed)
        self.fetch, self.clock = fetch, clock
        self.state_path = Path(state_path) if state_path else None
        self.lock = threading.Lock()
        self.transform = None; self.state = 'waiting'; self.confidence = None
        self.anchored_limits = anchored_limits
        self.last_fit = None  # (candidate, score, runner-up), before rounding for display
        self.last_candidates = None  # ranked distinct [(quality, transform), ...] from the last search
        self.source = None; self.received = 0.; self.last_scans = None
        self.down_since = None; self.drops = 0
        self.fetch_pose = fetch_pose; self.fast = None   # (pose, received) from the small status read
        self.stuck = None   # {'rejects', 'reason'} while Go2's mapper is rejecting scans: its pose is frozen
        self.map_epoch = None   # the mapper's own map ID, when it reports one: a new ID means a new origin
        self.moved_at = clock(); self.last_seen_pose = None; self.hold_until = 0.
        if self.state_path and self.state_path.is_file():
            try:
                saved = json.loads(self.state_path.read_text())
                if all(saved.get(k) == v for k, v in self.identity.items()):
                    self.transform = {'yaw_rad': float(saved['yaw_rad']), 'translation_xy_m': [float(v) for v in saved['translation_xy_m']]}
                    self.last_scans = int(saved['scans_published']); self.state = 'placed'
                    self.map_epoch = saved.get('map_epoch')
            except (ValueError, KeyError, TypeError):
                pass

    def save(self):
        if self.state_path and self.transform:
            self.state_path.write_text(json.dumps({**self.identity, **self.transform, 'scans_published': self.last_scans, 'map_epoch': self.map_epoch,
                                                   'display_only': True, 'saved_at_unix': self.clock()}))

    def read(self):
        """One poll of Go2. Keeps the last good map through link dropouts."""
        try:
            data = self.fetch()
            if data.get('schema') != 'wendy.go2-map-points.v1':
                raise ValueError('schema')
            tall = np.asarray(data['tall'], dtype=float).reshape(-1, 2)
            low = np.asarray(data['low'], dtype=float).reshape(-1, 2)
            pose = [float(v) for v in data['pose'][:4]]
            trajectory = np.asarray(data.get('trajectory', []), dtype=float).reshape(-1, 2)
            scans = int(data['scans_published'])
            if not (np.isfinite(tall).all() and np.isfinite(low).all() and np.isfinite(pose).all() and np.isfinite(trajectory).all()):
                raise ValueError('non_finite')
        except Exception:
            with self.lock:
                if self.down_since is None and self.source is not None:
                    self.down_since = self.clock()
            return False
        with self.lock:
            if self.last_scans is not None and scans < self.last_scans:
                # Mapper restarted: its origin moved, so the old placement is void.
                self.transform = None; self.state = 'locating'; self.confidence = None
                self.last_fit = None; self.last_candidates = None
            self.last_scans = scans
            self.source = {'tall': tall, 'low': low, 'pose': pose, 'trajectory': trajectory}
            if data.get('site_anchor') is not None:
                self.source['site_anchor'] = data['site_anchor']
            self.note_pose(pose)
            self.received = self.clock()
            if self.down_since is not None:
                self.drops += 1; self.down_since = None
        return True

    def read_pose(self):
        """Small, frequent pose read. The map itself is re-read far less often."""
        try:
            status = self.fetch_pose()['status']
            raw = status['slam_pose']
            pose = [float(raw['x']), float(raw['y']), 0., math.radians(float(raw['yaw_deg']))]
            scans = int(status['scans_published'])
            if not np.isfinite(pose).all():
                raise ValueError('non_finite')
            health = status.get('slam_health') or {}
            rejects = int(health.get('consecutive_rejects') or 0)
            # The mapper holds its pose while it rejects scans, so a fresh-looking pose can be metres out.
            stuck = {'rejects': rejects, 'reason': str(health.get('mismatch_reason') or '')[:60]} if rejects > 0 else None
            epoch = status.get('map_epoch')
        except Exception:
            return False
        with self.lock:
            self.stuck = stuck
            # A scan counter can pass its old value again after a restart; the map ID cannot be reused.
            if isinstance(epoch, str) and epoch:
                if self.map_epoch != epoch and (self.map_epoch is not None or self.transform is not None):
                    self.transform = None; self.state = 'locating'; self.confidence = None; self.source = None
                self.map_epoch = epoch
            if self.last_scans is not None and scans < self.last_scans:
                self.transform = None; self.state = 'locating'; self.confidence = None; self.source = None
                self.last_scans = scans
            self.fast = (pose, self.clock())
            self.note_pose(pose)
        return True

    def note_pose(self, pose):
        """Remember when Go2 last moved. Caller holds the lock."""
        last = self.last_seen_pose
        if last is None or math.hypot(pose[0]-last[0], pose[1]-last[1]) > MOVED_M \
                or abs(math.atan2(math.sin(pose[3]-last[3]), math.cos(pose[3]-last[3]))) > MOVED_RAD:
            if last is not None:
                self.moved_at = self.clock()
            self.last_seen_pose = list(pose)

    def hold(self, seconds):
        """Keep the placement exactly as it is for a while, for example while a route is being driven."""
        with self.lock:
            self.hold_until = max(self.hold_until, self.clock() + max(0., min(float(seconds), 180.)))

    def settled(self):
        """True when a correction may be applied. Caller holds the lock."""
        now = self.clock()
        return now >= self.hold_until and now - self.moved_at >= QUIET_S

    def current_pose(self):
        """Newest of the fast pose and the pose that came with the map. Caller holds the lock."""
        if self.source is None:
            return None, None
        if self.fast and self.fast[1] >= self.received:
            return self.fast
        return self.source['pose'], self.received

    def pose_status(self):
        with self.lock:
            pose, received = self.current_pose(); transform, state = self.transform, self.state
            if self.stuck and self.source is not None:
                state, transform = 'mapper_stuck', None
            result = {'schema': 'wendy.go2-pose.v1', **self.identity, 'display_only': True, 'navigation_ready': False,
                      'state': state if self.source is not None else 'waiting', 'pose': None,
                      'age_s': None if received is None else self.clock()-received}
        if pose is not None and transform is not None:
            x, y = to_site([pose[:2]], transform)[0]; yaw = pose[3] + transform['yaw_rad']
            result['pose'] = {'x': float(x), 'y': float(y), 'yaw_rad': math.atan2(math.sin(yaw), math.cos(yaw))}
        return result

    def navigation_input(self):
        """One consistent copy for the read-only route preview. Not a measured registration."""
        with self.lock:
            return {'state': self.state if self.source is not None else 'waiting', 'transform': self.transform,
                    'source': self.source, 'map_age_s': None if self.source is None else self.clock()-self.received,
                    'scans_published': self.last_scans, 'link_down': self.down_since is not None,
                    'confidence': self.confidence}

    def run_pose(self, stopping, interval=.33):
        while not stopping.is_set():
            started = time.monotonic()
            self.read_pose()
            stopping.wait(max(.05, interval-(time.monotonic()-started)))

    def placement_limits(self, source):
        if self.anchored_limits is not None and source and source.get('site_anchor'):
            return self.anchored_limits
        return MIN_TALL, MIN_SCORE, MIN_MARGIN

    def align(self):
        """Place, re-place or gently correct. Never guesses between look-alike spots."""
        with self.lock:
            if self.source is None:
                return
            source, transform = self.source, self.transform
            tall = source['tall']
            if self.stuck:
                return   # nothing to learn from a frozen pose; keep what we had
            settled = self.settled()
        if transform is not None and (not settled or self.field.quality(source, transform) >= LOST_SCORE):
            # Sticky: while Go2 moves, or a caller holds it, the placement is not touched at all,
            # not even re-located. At rest only a small, clearly better correction is taken.
            if settled:
                better = self.field.refine(tall, transform, gentle=True)
                if self.field.score(tall, better) > self.field.score(tall, transform) + REFINE_GAIN:
                    with self.lock:
                        if self.transform is transform and self.settled():
                            self.transform = better
                    self.save()
            with self.lock:
                if self.transform is not None:
                    self.state = 'placed'
            return
        min_tall, min_score, min_margin = self.placement_limits(source)
        if len(tall) < min_tall:
            with self.lock:
                self.transform = None; self.state = 'starting'; self.confidence = None
                self.last_fit = None; self.last_candidates = None
            return
        with self.lock:
            self.state = 'locating'
        if hasattr(self.field, 'locate_candidates'):
            ranked = self.field.locate_candidates(source)
            found, best, second = (ranked[0][1], ranked[0][0], (ranked[1][0] if len(ranked) > 1 else 0.)) if ranked else (
                {'yaw_rad': 0., 'translation_xy_m': [0., 0.]}, 0., 0.)
        else:
            found, best, second = self.field.locate(source)
            ranked = [(best, found)] if best > 0 else []
        with self.lock:
            self.last_fit = found, best, second
            self.last_candidates = ranked
            self.confidence = {'best': round(best, 3), 'runner_up': round(second, 3)}
            if best >= min_score and best-second >= min_margin:
                self.transform = found; self.state = 'placed'
            else:
                self.transform = None; self.state = 'unsure'
        self.save()

    def run(self, stopping, interval=4.):   # every map read costs Go2's mapper time it needs for scans
        while not stopping.is_set():
            started = time.monotonic()
            try:
                if self.read():
                    self.align()
            except Exception:
                pass
            stopping.wait(max(.2, interval-(time.monotonic()-started)))

    def status(self, point_limit=2500):
        with self.lock:
            source, transform, state = self.source, self.transform, self.state
            age = self.clock()-self.received if source is not None else None
            newest, _ = self.current_pose()
            stuck = self.stuck
            if stuck and source is not None:
                state, transform = 'mapper_stuck', None
            result = {'schema': 'wendy.go2-localization.v1', **self.identity, 'display_only': True, 'navigation_ready': False,
                      'state': state if source is not None else 'waiting', 'confidence': self.confidence, 'age_s': age,
                      'link': {'down': self.down_since is not None, 'drops': self.drops}, 'mapper': stuck,
                      'tall_cells': 0 if source is None else int(len(source['tall'])), 'tall_cells_needed': MIN_TALL,
                      'pose': None, 'transform': None, 'wall_agreement': None, 'tall': [], 'low': [], 'trajectory': [],
                      'doors': [], 'suggested_openings': []}
        if source is None or transform is None:
            return result
        thin = lambda rows: rows[::max(1, -(-len(rows)//point_limit))]
        tall = thin(source['tall']); site_tall = to_site(tall, transform)
        near = self.field.distances(site_tall) < .15
        x, y = to_site([newest[:2]], transform)[0]
        yaw = newest[3] + transform['yaw_rad']
        result.update({
            'pose': {'x': float(x), 'y': float(y), 'yaw_rad': math.atan2(math.sin(yaw), math.cos(yaw))},
            'transform': transform,
            'wall_agreement': float(np.mean(self.field.distances(to_site(source['tall'], transform)) < .1)) if len(source['tall']) else None,
            'tall': [[round(float(p[0]), 2), round(float(p[1]), 2), int(n)] for p, n in zip(site_tall, near)],
            'low': np.round(to_site(thin(source['low']), transform), 2).tolist(),
            'trajectory': np.round(to_site(source['trajectory'], transform), 2).tolist(),
            'doors': self.field.door_states(source, transform),
            'suggested_openings': self.field.suggested_openings(source, transform)})
        return result
