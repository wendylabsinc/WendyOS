#!/usr/bin/env python3
"""Check GitHub's release inventory against the files verified by the release job."""
import hashlib
import json
import os
from pathlib import Path
import sys


release = json.load(sys.stdin)
tag = os.environ['TAG']
draft = os.environ['PUBLISHED'] == 'false'
prerelease = os.environ['PRERELEASE'] == 'true'
if (release['tag_name'] != tag or release['draft'] is not draft
        or release['prerelease'] is not prerelease):
    sys.exit(f'::error::Release {tag} has the wrong tag, publication state or channel')

files = [Path(name) for name in os.environ['FILES'].splitlines()]
expected = {path.name for path in files}
if not files or len(files) != len(expected):
    sys.exit('::error::Expected a nonempty release inventory with unique filenames')

# A retry cannot reproduce timestamped signatures. Require both sidecars
# on main and compare the original build products to their GitHub digests.
if not draft and os.environ['GITHUB_REF'] == 'refs/heads/main':
    expected.update(f'{path.name}.{alg}.p7s' for path in files for alg in ('mldsa', 'ecdsa'))

assets = {asset['name']: asset for asset in release['assets']}
if not draft and not assets:
    sys.exit(f'::error::Release {tag} was published without assets. Start a new build with a new tag.')
if assets.keys() != expected or len(assets) != len(release['assets']):
    sys.exit(f'::error::Release {tag} has {len(assets)} assets, expected {len(expected)}. '
             f'Missing {sorted(expected - assets.keys())}, unexpected {sorted(assets.keys() - expected)}')
for name, asset in assets.items():
    if asset['state'] != 'uploaded' or asset['size'] <= 0:
        sys.exit(f'::error::Release asset {name} is incomplete')
for path in files:
    with path.open('rb') as source:
        digest = hashlib.file_digest(source, 'sha256').hexdigest()
    if assets[path.name].get('digest') != f'sha256:{digest}':
        sys.exit(f'::error::Release asset {path.name} differs from the verified file')
print(f'Verified {len(assets)} assets for {tag}')
