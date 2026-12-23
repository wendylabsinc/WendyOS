"""Conservative consumption of a verified WendyNet pair supplied by the bridge.

Authentication of the signed source envelopes belongs to robotspatial in the
Go bridge. This module is a second, local motion gate, not a signature verifier.
It retains original acquisition/deadline values and never extrapolates a pose.
"""
from __future__ import annotations

import copy
from datetime import datetime
import hashlib
import json
import math
import re

import numpy as np


MAX_SAMPLE_AGE_NS = 900_000_000
MAX_PHYSICAL_AGE_NS = 1_500_000_000
MAX_POSITION_STD_M = .15
MAX_YAW_STD_RAD = .15


class Unavailable(ValueError):
    """Evidence may be refreshed; it never authorizes continued movement."""


def unix_ns(value):
    # datetime keeps only microseconds; preserve the RFC3339 nanosecond suffix.
    if not isinstance(value, str):
        raise ValueError('missing original World deadline')
    match = re.fullmatch(r'(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?(Z|[+-]\d\d:\d\d)', value)
    if not match:
        raise ValueError('invalid World deadline')
    prefix, fraction, zone = match.groups()
    seconds = int(datetime.fromisoformat(prefix+('+00:00' if zone == 'Z' else zone)).timestamp())
    return seconds*1_000_000_000+int((fraction or '').ljust(9, '0') or '0')


def integer(value, name, minimum=0):
    if isinstance(value, bool) or not isinstance(value, int) or value < minimum:
        raise ValueError(f'invalid {name}')
    return value


def matrix(value, size):
    result = np.asarray(value, dtype=float)
    if result.size != size*size:
        raise ValueError('invalid pose covariance dimensions')
    result = result.reshape(size, size)
    if not np.isfinite(result).all() or not np.allclose(result, result.T, atol=1e-8, rtol=0):
        raise ValueError('invalid pose covariance')
    if np.linalg.eigvalsh(result).min() <= 0:
        raise ValueError('pose covariance is not positive definite')
    return result


def check_uncertainty(covariance):
    if math.sqrt(float(np.linalg.eigvalsh(covariance[:2, :2]).max())) > MAX_POSITION_STD_M:
        raise ValueError('position uncertainty exceeds approach budget')
    if math.sqrt(float(covariance[-1, -1])) > MAX_YAW_STD_RAD:
        raise ValueError('heading uncertainty exceeds approach budget')


class PeerStore:
    def __init__(self, *, run_id, epoch, anchor_unix_ns, frame, blueprint_id, robots):
        self.run_id, self.epoch, self.anchor = run_id, epoch, anchor_unix_ns
        self.frame, self.blueprint_id, self.robots = copy.deepcopy(frame), blueprint_id, set(robots)
        self.pairs, self.high_water = {}, {}

    def _position(self, value, now_sim_ns, now_unix_ns):
        if not isinstance(value, dict):
            raise ValueError('missing verified position')
        name, observation = value.get('robot_id'), value.get('observation', {})
        if name not in self.robots or observation.get('robot_id') != name or observation.get('kind') != 'pose':
            raise ValueError('uncommissioned robot position')
        if (observation.get('run_id') != self.run_id or observation.get('simulation_epoch') != self.epoch
                or observation.get('simulation_anchor_unix_ns') != self.anchor
                or observation.get('frame') != self.frame or observation.get('blueprint_sha256') != self.blueprint_id
                or observation.get('axes') != 'ENU: x east, y north, z up'):
            raise ValueError('peer run, epoch, frame or blueprint mismatch')
        stamp = integer(observation.get('simulation_ns'), 'acquisition simulation time')
        physical = integer(observation.get('captured_unix_ns'), 'acquisition physical time', 1)
        physical_until = unix_ns(value.get('physical_valid_until'))
        sample_until = unix_ns(value.get('sample_valid_until'))
        if now_sim_ns < stamp or now_unix_ns < physical:
            raise ValueError('peer pose is future dated')
        position = np.asarray(observation.get('position_m'), dtype=float)
        quaternion = np.asarray(observation.get('quaternion_wxyz'), dtype=float)
        if position.shape != (3,) or not np.isfinite(position).all():
            raise ValueError('invalid peer position')
        if quaternion.shape != (4,) or not np.isfinite(quaternion).all() or abs(np.linalg.norm(quaternion)-1.) > 1e-5:
            raise ValueError('invalid peer orientation')
        covariance = matrix(observation.get('covariance'), 6)
        check_uncertainty(covariance)
        source = value.get('source', {})
        if not isinstance(source, dict) or any(not isinstance(source.get(k), str) or not source[k] for k in ('device', 'app', 'service', 'stream')):
            raise ValueError('missing commissioned source')
        version = value.get('version', {})
        version = (integer(version.get('epoch'), 'source epoch', 1), integer(version.get('sequence'), 'source sequence', 1))
        digest = value.get('envelope_sha256', '')
        record = value.get('record_sha256', '')
        if not all(isinstance(s, str) and re.fullmatch('[a-f0-9]{64}', s) for s in (digest, record)):
            raise ValueError('missing signed peer provenance')
        old = self.high_water.get(name)
        if old and (version < old[0] or version == old[0] and digest != old[1]):
            raise ValueError('replayed or conflicting source version')
        if now_sim_ns-stamp > MAX_SAMPLE_AGE_NS or now_unix_ns-physical > MAX_PHYSICAL_AGE_NS:
            raise Unavailable('peer pose is stale')
        if now_unix_ns >= physical_until or self.anchor+now_sim_ns >= sample_until:
            raise Unavailable('original peer deadline expired')
        return name, observation, covariance, version, digest

    def put(self, pair, now_sim_ns, now_unix_ns):
        if not isinstance(pair, dict):
            raise ValueError('expected verified robotspatial.Pair')
        requester = self._position(pair.get('requester'), now_sim_ns, now_unix_ns)
        helper = self._position(pair.get('helper'), now_sim_ns, now_unix_ns)
        if requester[0] == helper[0]:
            raise ValueError('requester and helper must differ')
        if abs(requester[1]['simulation_ns']-helper[1]['simulation_ns']) > 250_000_000:
            raise ValueError('peer samples are not contemporaneous')
        # A caller cannot mutate admitted packets after validation.
        copied = copy.deepcopy(pair)
        self.pairs[(requester[0], helper[0])] = copied
        for name, _, _, version, digest in (requester, helper):
            self.high_water[name] = version, digest
        return {'requester': requester[0], 'helper': helper[0], 'accepted': True,
                'source': copied['requester']['source'], 'version': copied['requester']['version']}

    def get(self, requester, helper, now_sim_ns, now_unix_ns):
        pair = self.pairs.get((requester, helper))
        if pair is None:
            raise Unavailable('waiting for authenticated peer positions')
        self._position(pair['requester'], now_sim_ns, now_unix_ns)
        self._position(pair['helper'], now_sim_ns, now_unix_ns)
        return copy.deepcopy(pair)

    def clear(self):
        self.pairs.clear()


def packet_digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(',', ':'), allow_nan=False).encode()).hexdigest()
