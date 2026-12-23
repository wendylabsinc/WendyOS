"""Fixed-camera matrix configuration, without rendering dependencies."""
import math

DEFAULTS = dict(placement='wall', fov_knowledge='known', hfov_deg=68., noise='baseline',
                reference='geometry', fov_min_deg=35., fov_max_deg=110.,
                yaw_offset_deg=0., pitch_offset_deg=0., roll_deg=0.,
                estimator='baseline', reference_coverage='baseline')


def validate(options):
    if set(options) - DEFAULTS.keys():
        raise ValueError('Unknown camera option')
    o = {**DEFAULTS, **options}
    for key, choices in dict(placement=('wall', 'corner'), fov_knowledge=('known', 'unknown'),
                             noise=('baseline', 'mild'), reference=('geometry', 'gaussian'),
                             estimator=('baseline', 'multiview', 'refined'), reference_coverage=('baseline', 'wide')).items():
        if o[key] not in choices:
            raise ValueError(f'Unsupported {key}')
    for key in ('hfov_deg', 'fov_min_deg', 'fov_max_deg'):
        if type(o[key]) not in (int, float) or not math.isfinite(o[key]) or not 10 < o[key] < 170:
            raise ValueError(f'Invalid {key}')
    if o['fov_min_deg'] >= o['fov_max_deg']:
        raise ValueError('FoV interval must increase')
    if o['reference'] == 'gaussian' and o['reference_coverage'] != 'baseline':
        raise ValueError('Gaussian coverage is supplied by its reference manifest')
    for key in ('yaw_offset_deg', 'pitch_offset_deg', 'roll_deg'):
        value = o[key]
        if type(value) not in (int, float) or not math.isfinite(value) or not -180 <= value <= 180:
            raise ValueError(f'{key} must be finite and between -180 and 180 degrees')
    return o

