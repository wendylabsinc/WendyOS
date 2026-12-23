"""Bounded observation evidence; never supplies floor or pose to the controller."""
from collections import Counter
import hashlib
import json
from pathlib import Path
import re

import numpy as np


class ObservationDiagnostics:
    def __init__(self, episode, enabled=False, root=Path('/episodes/observations')):
        if not re.fullmatch(r'[A-Za-z0-9_-]{1,100}', episode):
            raise ValueError('Invalid observation episode ID')
        self.folder = Path(root) / episode if enabled else None
        self.counts = Counter()
        self.latest = {}
        self.artifacts = []
        self.last_saved = float('-inf')

    def reject(self, reason, **measurements):
        self.counts[reason] += 1
        self.latest.update(measurements)

    def accept(self, observation, age_s, skew_s):
        self.counts['accepted_cloud'] += 1
        points = np.asarray(observation['points'])
        delta = points[:, :2] - observation['odom'][:2]
        distance = np.linalg.norm(delta, axis=1)
        near = points[(distance >= .35) & (distance <= 1.5)]
        # Mirror native 10 cm column support for diagnosis, without making
        # a floor-validity decision or returning these cells to the estimator.
        near = near[near[:, 2] <= .9]
        cells, indices = np.unique(np.floor(near[:, :2] / .1).astype(int), axis=0, return_inverse=True)
        tops = np.full(len(cells), -np.inf)
        np.maximum.at(tops, indices, near[:, 2])
        cells = cells[(tops >= -.25) & (tops <= .20)]
        relative = (cells + .5) * .1 - observation['odom'][:2]
        quadrants = [int(np.sum(((relative[:, 0] >= 0) == x) & ((relative[:, 1] >= 0) == y)))
                     for x, y in ((True, True), (False, True), (False, False), (True, False))]
        self.latest = dict(cloud_age_s=age_s, pose_cloud_skew_s=skew_s,
                           points=len(points), nearby_floor_candidate_cells=len(cells),
                           nearby_floor_candidate_quadrants=quadrants,
                           height_m=observation['height'], up=observation['up'])
        if self.folder is None or len(self.artifacts) >= 8 or observation['stamp'] - self.last_saved < 1:
            return
        self.folder.mkdir(parents=True, exist_ok=True)
        path = self.folder / f'cloud-{len(self.artifacts):02d}.npz'
        np.savez_compressed(path, points=points.astype('<f4'), odom=observation['odom'],
                            stamp=observation['stamp'], height=observation['height'],
                            up=observation['up'], neutral=observation['neutral'])
        self.artifacts.append(dict(path=str(path), sha256=hashlib.sha256(path.read_bytes()).hexdigest()))
        self.last_saved = observation['stamp']
        self.save()

    def report(self):
        return dict(counts=dict(self.counts), latest=dict(self.latest), artifacts=list(self.artifacts),
                    floor_metrics='Diagnostic candidate counts; native classifier remains authoritative')

    def save(self):
        if self.folder is not None:
            self.folder.mkdir(parents=True, exist_ok=True)
            path = self.folder / 'diagnostics.json'
            temp = path.with_suffix('.tmp')
            temp.write_text(json.dumps(self.report(), indent=2))
            temp.replace(path)


def containment(record, owner_released):
    """Command containment is separate from task success and physical stopping."""
    commands = record.get('command_transport', {})
    diagnostics = record.get('sensor_diagnostics', {}).get('counts', {})
    stale_only = diagnostics.get('stale_cloud', 0) > 0 and diagnostics.get('accepted_cloud', 0) == 0
    expired = commands.get('expired', 0) > 0
    evidence = dict(owner_released=owner_released, stale_only=stale_only,
                    expired_commands=commands.get('expired', 0),
                    motion_delivered=commands.get('motion_delivered'),
                    stops_delivered=commands.get('stops_delivered'), physical_stop_verified=False)
    if not (stale_only or expired):
        evidence['outcome'] = 'not_exercised'
    elif commands.get('motion_delivered') == 0 and owner_released:
        evidence['outcome'] = 'contained_without_motion_commands'
    else:
        evidence['outcome'] = 'requires_stop_measurement'
    return evidence
