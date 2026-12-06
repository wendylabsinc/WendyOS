"""Combine landmark agreement across reference views before geometric verification."""
import hashlib
from collections import OrderedDict
import numpy as np
import camera_multiview as multiview

landmarks = multiview.landmarks


def match_hypotheses(image, reference):
    singles = multiview.match_hypotheses(image, reference)
    return singles + consensus_hypotheses(singles)


def consensus_hypotheses(singles):
    if not singles or not sum(len(pair[0]) for pair in singles):
        return []
    xyz = np.concatenate([pair[0] for pair in singles])
    pixels = np.concatenate([pair[1] for pair in singles])
    sources = np.concatenate([np.full(len(pair[0]), i) for i, pair in enumerate(singles)])
    agree = ((np.sum((xyz[:, None]-xyz[None, :])**2, axis=2) < .10**2)
             & (np.sum((pixels[:, None]-pixels[None, :])**2, axis=2) < 3.**2))
    votes = np.array([len(np.unique(sources[mask])) for mask in agree])
    pooled = []
    for minimum in (2, 3):
        indices = np.flatnonzero(votes >= minimum)
        indices = indices[np.argsort(-votes[indices], kind='stable')]
        points = np.array([np.median(xyz[agree[i]], axis=0) for i in indices]).reshape(-1, 3)
        locations = np.array([np.median(pixels[agree[i]], axis=0) for i in indices]).reshape(-1, 2)
        pooled.append(multiview.unique_pairs(points, locations, reject_conflicts=True))
    return pooled



def localize(image, reference, known_K=None, fov_range=(35., 110.)):
    # Separate cache prevents reuse of unpooled v1 hypotheses.
    cache = reference.setdefault('_pooled_query_cache', OrderedDict())
    key = (image.shape, str(image.dtype), hashlib.sha256(image.tobytes()).digest())
    if key not in cache:
        cache[key] = match_hypotheses(image, reference)
        if len(cache) > 64:
            cache.popitem(last=False)
    result = multiview.localize(image, {'_query_cache': cache}, known_K, fov_range)
    result['matcher'] = 'consensus-multiview-v2'
    return result
