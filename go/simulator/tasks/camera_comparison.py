"""Compare complete, paired fixed-camera experiments without dropping failures."""
import argparse
from collections import Counter
import json
from pathlib import Path


def key(row):
    case = row['case']
    options = case['options']
    return (case['robot'], case['seed'], *(options.get(k, 0.) for k in (
        'placement', 'fov_knowledge', 'hfov_deg', 'noise', 'yaw_offset_deg', 'pitch_offset_deg', 'roll_deg')))


def outcome(row):
    result = row['result']
    if result.get('failure_kind') == 'setup_failed':
        return 'setup_failed'
    if result.get('status') == 'stopped':
        return 'stopped'
    if result.get('success'):
        return 'passed'
    return 'confident_wrong' if result.get('confident') else 'abstained'


def counts(rows):
    values = Counter(outcome(row) for row in rows)
    return {k: values[k] for k in ('passed', 'confident_wrong', 'abstained', 'setup_failed', 'stopped')}


def compare(baseline, candidate):
    left = {key(r): r for r in baseline}
    right = {key(r): r for r in candidate}
    if not left or len(left) != len(baseline) or len(right) != len(candidate):
        raise ValueError('Select one nonempty, distinct cohort per estimator')
    if left.keys() != right.keys():
        raise ValueError('Cohorts must have exactly the same camera conditions and seeds')
    verified = missing = 0
    transitions = Counter()
    for k in left:
        a, b = left[k], right[k]
        if a['room_revision'] != b['room_revision']:
            raise ValueError('Cannot compare different room revisions as paired trials')
        a_hash, b_hash = (r['result'].get('query_pixels_sha256') for r in (a, b))
        if a_hash is None or b_hash is None:
            missing += 1
        elif a_hash != b_hash:
            raise ValueError('Paired trials have different query pixels')
        else:
            verified += 1
        transitions[f'{outcome(a)} -> {outcome(b)}'] += 1
    return dict(trials_per_estimator=len(left), identical_query_pairs=verified,
        pairs_without_both_pixel_hashes=missing, baseline=counts(baseline), candidate=counts(candidate),
        transitions=dict(transitions), by_fov_knowledge={mode: dict(
            baseline=counts([r for r in baseline if r['case']['options']['fov_knowledge'] == mode]),
            candidate=counts([r for r in candidate if r['case']['options']['fov_knowledge'] == mode]))
            for mode in ('known', 'unknown')})


def read(path, suite, estimator=None):
    rows = [json.loads(line) for line in path.read_text().splitlines() if line.strip()]
    return [r for r in rows if (suite is None or r['case']['suite'] == suite)
            and (estimator is None or r['case']['options']['estimator'] == estimator)]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('baseline', type=Path)
    parser.add_argument('candidate', type=Path)
    parser.add_argument('--baseline-suite')
    parser.add_argument('--candidate-suite')
    parser.add_argument('--baseline-estimator', choices=('baseline', 'multiview', 'refined'))
    parser.add_argument('--candidate-estimator', choices=('baseline', 'multiview', 'refined'))
    args = parser.parse_args()
    try:
        report = compare(read(args.baseline, args.baseline_suite, args.baseline_estimator),
                         read(args.candidate, args.candidate_suite, args.candidate_estimator))
    except ValueError as exc:
        parser.error(str(exc))
    print(json.dumps(report, indent=2))


if __name__ == '__main__':
    main()
