"""Transactional measured-ray maps; no simulator geometry or object identities.

The caller supplies rays in a room's metric frame and owns localization. Frozen
localization anchors, growing structure and mutable furniture are separate layers. Only a measured hit
can supply free evidence before its endpoint; a missing return supplies none.
"""
import hashlib
import json
import math
from pathlib import Path
import sqlite3
import uuid

import numpy as np


class MapBudgetError(RuntimeError):
    pass


class ObservationOrderError(ValueError):
    pass


def _json(value):
    return json.dumps(value, sort_keys=True, separators=(',', ':'), allow_nan=False)


def _hash(value):
    return hashlib.sha256(_json(value).encode()).hexdigest()


DEFAULTS = dict(voxel_size=.05, min_views=3, view_separation_m=.20,
                min_time_separation_ns=100_000_000, min_confidence=.90,
                structure_height=1.3, floor_height=.05, max_cells=50_000,
                max_pending=20_000, max_captures=100_000, max_revisions=10_000,
                max_disk_bytes=256*1024*1024, max_event_bytes=128*1024,
                max_rays=4096, max_ray_length=50., max_ray_voxels=4096)


class MapStore:
    def __init__(self, root, **options):
        unknown = set(options)-set(DEFAULTS)
        if unknown:
            raise TypeError(f'Unknown map options: {sorted(unknown)}')
        self.root = Path(root)
        self.root.mkdir(parents=True, exist_ok=True)
        self.db = sqlite3.connect(self.root/'maps.sqlite3', isolation_level=None)
        self.db.row_factory = sqlite3.Row
        self.db.execute('PRAGMA journal_mode=DELETE')
        self.db.execute('PRAGMA synchronous=FULL')
        self.db.executescript('''
          CREATE TABLE IF NOT EXISTS metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL);
          CREATE TABLE IF NOT EXISTS rooms (id TEXT PRIMARY KEY, state TEXT NOT NULL,
            provenance TEXT NOT NULL, epoch INTEGER, sequence INTEGER, timestamp_ns INTEGER,
            revision TEXT, merged_into TEXT);
          CREATE TABLE IF NOT EXISTS anchors (room TEXT, x INTEGER, y INTEGER, z INTEGER,
            PRIMARY KEY(room,x,y,z));
          CREATE TABLE IF NOT EXISTS anchor_sets (room TEXT PRIMARY KEY, revision TEXT NOT NULL, points TEXT);
          CREATE TABLE IF NOT EXISTS cells (room TEXT, layer TEXT, x INTEGER, y INTEGER, z INTEGER,
            PRIMARY KEY(room,layer,x,y,z));
          CREATE TABLE IF NOT EXISTS pending (room TEXT, layer TEXT, x INTEGER, y INTEGER, z INTEGER,
            desired INTEGER, evidence TEXT NOT NULL, PRIMARY KEY(room,layer,x,y,z));
          CREATE TABLE IF NOT EXISTS captures (room TEXT, id TEXT, digest TEXT NOT NULL, result TEXT NOT NULL,
            PRIMARY KEY(room,id));
          CREATE TABLE IF NOT EXISTS merges (digest TEXT PRIMARY KEY, result TEXT NOT NULL);
          CREATE TABLE IF NOT EXISTS revisions (hash TEXT PRIMARY KEY, room TEXT NOT NULL,
            serial INTEGER NOT NULL, event TEXT NOT NULL, UNIQUE(room,serial));
          CREATE TRIGGER IF NOT EXISTS immutable_revision_update BEFORE UPDATE ON revisions
            BEGIN SELECT RAISE(ABORT,'revisions are immutable'); END;
          CREATE TRIGGER IF NOT EXISTS immutable_revision_delete BEFORE DELETE ON revisions
            BEGIN SELECT RAISE(ABORT,'revisions are immutable'); END;
        ''')
        if 'points' not in {row[1] for row in self.db.execute('PRAGMA table_info(anchor_sets)')}:
            self.db.execute('ALTER TABLE anchor_sets ADD COLUMN points TEXT')
        previous = self.db.execute("SELECT value FROM metadata WHERE key='config'").fetchone()
        self.config = json.loads(previous[0]) if previous else {**DEFAULTS, **options}
        if previous and any(self.config[k] != v for k, v in options.items()):
            raise ValueError('Existing map configuration differs from requested options')
        c = self.config
        if not (0 < c['voxel_size'] <= 1 and 2 <= c['min_views'] <= 16
                and c['view_separation_m'] > 0 and c['min_time_separation_ns'] > 0
                and 0 <= c['min_confidence'] <= 1 and c['structure_height'] > c['floor_height']
                and 4096 <= c['max_event_bytes'] <= 128*1024
                and c['max_disk_bytes'] >= 1024*1024):
            raise ValueError('Invalid map evidence or storage configuration')
        for key in ('max_cells', 'max_pending', 'max_captures', 'max_revisions', 'max_rays', 'max_ray_voxels'):
            if type(c[key]) is not int or c[key] < 1:
                raise ValueError(f'Invalid {key}')
        if not previous:
            self.db.execute("INSERT INTO metadata VALUES ('config',?)", (_json(c),))
        page_size = self.db.execute('PRAGMA page_size').fetchone()[0]
        self.db.execute(f"PRAGMA max_page_count={c['max_disk_bytes']//page_size}")
        # Upgrade maps created before localization anchors were separate. This
        # marker makes the copy one-time; later structural additions never enter it.
        def migrate_anchors():
            for room in self.db.execute("SELECT id,revision FROM rooms WHERE state='accepted' AND id NOT IN (SELECT room FROM anchor_sets)").fetchall():
                self._freeze_anchors(room['id'], room['revision'])
        self._transaction(migrate_anchors)

    def close(self):
        self.db.close()

    def __enter__(self):
        return self

    def __exit__(self, *_):
        self.close()

    def _room(self, room_id):
        room = self.db.execute('SELECT * FROM rooms WHERE id=?', (room_id,)).fetchone()
        if room is None:
            raise KeyError(f'Unknown room: {room_id}')
        if room['merged_into']:
            raise ValueError(f"Room was merged into {room['merged_into']}")
        return room

    def _count(self, table):
        return self.db.execute(f'SELECT COUNT(*) FROM {table}').fetchone()[0]

    def _budget(self):
        for table, limit in [('cells','max_cells'), ('pending','max_pending'),
                             ('revisions','max_revisions')]:
            if self._count(table) > self.config[limit]:
                raise MapBudgetError(f'{limit} reached; transaction was rejected')

    def stats(self):
        """Owner-thread capacity snapshot; no history is pruned automatically.

        The disk limit applies to the main database. SQLite's transient rollback
        journal can additionally approach one database's size during a transaction.
        Free pages can be reused even when the file has reached its size limit.
        """
        tables = ('cells', 'pending', 'captures', 'revisions')
        usage = {table: self._count(table) for table in tables}
        limits = {table: self.config['max_'+table] for table in tables}
        remaining = {table: max(0, limits[table]-usage[table]) for table in tables}
        page_size = self.db.execute('PRAGMA page_size').fetchone()[0]
        pages = self.db.execute('PRAGMA page_count').fetchone()[0]
        free_pages = self.db.execute('PRAGMA freelist_count').fetchone()[0]
        max_pages = self.db.execute('PRAGMA max_page_count').fetchone()[0]
        reusable_bytes = (max_pages-pages+free_pages)*page_size
        fractions = [usage[k]/limits[k] for k in tables if k != 'captures']
        fractions.append((pages-free_pages)/max_pages)
        state = 'at_capacity' if max(fractions) >= 1 else 'near_capacity' if max(fractions) >= .9 else 'available'
        journal = self.root/'maps.sqlite3-journal'
        evictions = self.db.execute("SELECT value FROM metadata WHERE key='capture_cache_evictions'").fetchone()
        return dict(state=state, usage=usage, limits=limits, remaining=remaining,
                    capture_cache=dict(at_capacity=usage['captures'] >= limits['captures'],
                        evicted=int(evictions[0]) if evictions else 0,
                        policy='evict oldest cache rows; retain immutable revision history',
                        idempotency_scope='retained capture IDs; older replay is rejected by epoch/sequence/time ordering'),
                    rooms=self._count('rooms'),
                    database=dict(allocated_bytes=pages*page_size, reusable_free_bytes=free_pages*page_size,
                                  max_bytes=max_pages*page_size, remaining_allocatable_or_reusable_bytes=reusable_bytes,
                                  journal_bytes=journal.stat().st_size if journal.exists() else 0,
                                  limit_scope='main database; transient rollback journal is additional'),
                    behavior_at_limit='cell/pending/revision/disk limits reject atomically; full capture cache evicts oldest rows')

    def _trim_capture_cache(self):
        excess = self._count('captures')-self.config['max_captures']
        if excess <= 0:
            return
        self.db.execute('DELETE FROM captures WHERE rowid IN (SELECT rowid FROM captures ORDER BY rowid LIMIT ?)', (excess,))
        previous = self.db.execute("SELECT value FROM metadata WHERE key='capture_cache_evictions'").fetchone()
        count = (int(previous[0]) if previous else 0)+excess
        self.db.execute("INSERT OR REPLACE INTO metadata VALUES ('capture_cache_evictions',?)", (str(count),))

    @staticmethod
    def _pack_result(result):
        compact = {key:value for key,value in result.items() if key != 'events'}
        compact['event_hashes'] = [event['hash'] for event in result.get('events', [])]
        return _json(compact)

    def _unpack_result(self, raw):
        result = json.loads(raw)
        # Earlier stores embedded event payloads. Keep them readable without
        # rewriting or deleting immutable history during this format upgrade.
        if 'event_hashes' in result:
            hashes = result.pop('event_hashes')
            result['events'] = []
            for digest in hashes:
                row = self.db.execute('SELECT event FROM revisions WHERE hash=?', (digest,)).fetchone()
                if row is None:
                    raise RuntimeError('Capture references a missing immutable revision')
                result['events'].append(json.loads(row[0]))
        return result

    def _transaction(self, operation):
        # Internal replay operations join their enclosing merge transaction.
        # The outer owner alone commits or rolls back all nested changes.
        if self.db.in_transaction:
            result = operation()
            self._budget()
            return result
        self.db.execute('BEGIN IMMEDIATE')
        try:
            result = operation()
            self._budget()
            self.db.execute('COMMIT')
            return result
        except BaseException as exc:
            if self.db.in_transaction:
                self.db.execute('ROLLBACK')
            if isinstance(exc, sqlite3.OperationalError) and 'full' in str(exc).lower():
                raise MapBudgetError('Map disk budget reached; transaction was rejected') from exc
            raise

    def create_room(self, room_id=None, provenance=None):
        room_id = room_id or str(uuid.uuid4())
        if not isinstance(room_id, str) or not 1 <= len(room_id) <= 128:
            raise ValueError('Room ID must be a short nonempty string')
        def create():
            self.db.execute('INSERT INTO rooms(id,state,provenance) VALUES (?,?,?)',
                            (room_id, 'provisional', _json(provenance or {})))
            self._events(room_id, 'create', [], provenance=provenance or {})
            return room_id
        return self._transaction(create)

    def _events(self, room_id, kind, operations, *, provenance=None):
        """Chunk before persisting, retaining a verifiable parent hash chain."""
        parent = self._room(room_id)['revision']
        serial = self.db.execute('SELECT COUNT(*) FROM revisions WHERE room=?', (room_id,)).fetchone()[0] + 1
        events, remaining = [], list(operations)
        while remaining or not events:
            chunk = []
            def event_for(ops):
                capture_ids = sorted({v['capture_id'] for op in ops for v in op.get('evidence', [])})
                timestamps = [v['timestamp_ns'] for op in ops for v in op.get('evidence', [])]
                event = dict(schema='wendy.measured-map-revision.v1', room_id=room_id,
                             serial=serial, parent=parent, kind=kind, operations=ops,
                             voxel_size_m=self.config['voxel_size'],
                             capture_ids=capture_ids, timestamp_ns_range=[min(timestamps),max(timestamps)] if timestamps else None,
                             provenance=provenance or {})
                if ops:
                    voxels = np.asarray([op['voxel'] for op in ops])
                    event['changed_region_m'] = [(voxels.min(axis=0)*self.config['voxel_size']).tolist(),
                                                 ((voxels.max(axis=0)+1)*self.config['voxel_size']).tolist()]
                else:
                    event['changed_region_m'] = None
                event['hash'] = _hash(event)
                return event
            while remaining:
                candidate = chunk+[remaining[0]]
                if len(_json(event_for(candidate)).encode()) > self.config['max_event_bytes']:
                    if not chunk:
                        raise MapBudgetError('One revision operation exceeds event byte budget')
                    break
                chunk.append(remaining.pop(0))
            event = event_for(chunk)
            if len(_json(event).encode()) > self.config['max_event_bytes']:
                raise MapBudgetError('Revision metadata exceeds event byte budget')
            self.db.execute('INSERT INTO revisions VALUES (?,?,?,?)',
                            (event['hash'], room_id, serial, _json(event)))
            events.append(event)
            parent = event['hash']
            serial += 1
        self.db.execute('UPDATE rooms SET revision=? WHERE id=?', (parent, room_id))
        return events

    def snapshot(self, room_id):
        room = self._room(room_id)
        result = dict(room_id=room_id, state=room['state'], revision=room['revision'],
                      voxel_size=self.config['voxel_size'], structure=[], furniture=[], localization_structure=[],
                      provenance=json.loads(room['provenance']))
        for row in self.db.execute('SELECT layer,x,y,z FROM cells WHERE room=? ORDER BY layer,x,y,z', (room_id,)):
            result[row['layer']].append([(row[k]+.5)*self.config['voxel_size'] for k in ('x','y','z')])
        anchors = self.db.execute('SELECT x,y,z FROM anchors WHERE room=? ORDER BY x,y,z', (room_id,))
        result['localization_structure'] = [[(r[k]+.5)*self.config['voxel_size'] for k in ('x','y','z')] for r in anchors]
        anchor_set = self.db.execute('SELECT revision,points FROM anchor_sets WHERE room=?', (room_id,)).fetchone()
        if anchor_set and anchor_set['points'] is not None:
            result['localization_structure'] = json.loads(anchor_set['points'])
        result['localization_revision'] = anchor_set['revision'] if anchor_set else None
        return result

    def list_rooms(self, include_merged=False):
        query = 'SELECT id FROM rooms'
        if not include_merged:
            query += ' WHERE merged_into IS NULL'
        return [r[0] for r in self.db.execute(query+' ORDER BY id')]

    def history(self, room_id, after_revision=0):
        if isinstance(after_revision, str):
            row = self.db.execute('SELECT serial FROM revisions WHERE room=? AND hash=?', (room_id,after_revision)).fetchone()
            if row is None:
                raise KeyError('Unknown revision hash')
            after_revision = row[0]
        if type(after_revision) is not int or after_revision < 0:
            raise ValueError('after_revision must be a serial or revision hash')
        return [json.loads(row[0]) for row in self.db.execute(
            'SELECT event FROM revisions WHERE room=? AND serial>? ORDER BY serial', (room_id,after_revision))]

    def revisions(self, room_id):
        return [json.loads(row[0]) for row in self.db.execute('SELECT event FROM revisions WHERE room=? ORDER BY serial', (room_id,))]

    def _freeze_anchors(self, room_id, revision, points=None):
        if points is None:
            self.db.execute("INSERT INTO anchors SELECT room,x,y,z FROM cells WHERE room=? AND layer='structure'", (room_id,))
        self.db.execute('INSERT INTO anchor_sets(room,revision,points) VALUES (?,?,?)',
                        (room_id,revision,_json(points) if points is not None else None))

    def accept_room(self, room_id, provenance=None, localization_structure=None):
        """Freeze confirmed voxels or a bounded measured scan/odometry anchor map.

        The caller must establish viewpoint support and records supporting capture
        IDs in provenance. No source geometry or semantic classification is used.
        Exact optional anchor coordinates persist separately from voxel occupancy;
        their hash is covered by the immutable acceptance revision.
        """
        points = None
        details = dict(provenance or {})
        if localization_structure is not None:
            array = np.asarray(localization_structure, dtype=float)
            if (array.ndim != 2 or array.shape[1:] != (3,) or not 1 <= len(array) <= 4096
                    or not np.isfinite(array).all() or not (np.abs(array[:,:2]) < 1000).all()
                    or not ((array[:,2] >= 1.3) & (array[:,2] <= 2.8)).all()):
                raise ValueError('Measured localization anchors require 1..4096 finite Nx3 points, |XY|<1000 and 1.3<=Z<=2.8')
            points = array.tolist()
            details['localization_anchor'] = dict(source='measured_scan_odometry',
                frame='room_xy_floor_relative_z_metres', count=len(points), sha256=_hash(points))
        def accept():
            room = self._room(room_id)
            if room['state'] == 'accepted':
                if points is not None and points != self.snapshot(room_id)['localization_structure']:
                    raise ValueError('Accepted localization anchors are immutable')
                return dict(room_id=room_id, revision=room['revision'], events=[], reason='already_accepted')
            if not self.db.execute("SELECT 1 FROM cells WHERE room=? AND layer='structure' LIMIT 1", (room_id,)).fetchone():
                raise ValueError('Cannot accept a room without measured structure')
            self.db.execute("UPDATE rooms SET state='accepted' WHERE id=?", (room_id,))
            events = self._events(room_id, 'accept_structure', [], provenance=details)
            self._freeze_anchors(room_id, events[-1]['hash'], points)
            return dict(room_id=room_id, revision=events[-1]['hash'], events=events)
        return self._transaction(accept)

    def _voxel(self, xyz):
        return tuple(np.floor(np.asarray(xyz)/self.config['voxel_size']).astype(int).tolist())

    def _ray_cells(self, start, end):
        """Exact voxel traversal up to (excluding) the measured endpoint voxel."""
        size = self.config['voxel_size']
        current = list(self._voxel(start))
        target = self._voxel(end)
        step, tdelta, tmax = [], [], []
        for i in range(3):
            direction = float(end[i]-start[i])
            sign = 1 if direction > 0 else -1 if direction < 0 else 0
            step.append(sign)
            tdelta.append(size/abs(direction) if direction else math.inf)
            boundary = (current[i]+(sign > 0))*size
            tmax.append((boundary-start[i])/direction if direction else math.inf)
        for _ in range(sum(abs(target[i]-current[i]) for i in range(3))+1):
            if tuple(current) == target:
                break
            yield tuple(current)
            crossing = min(tmax)
            # Skip cells touched only at a corner or edge, which do not provide
            # positive-length free-ray evidence.
            for i in range(3):
                if abs(tmax[i]-crossing) <= 1e-12:
                    current[i] += step[i]
                    tmax[i] += tdelta[i]

    def ingest(self, room_id, *, capture_id, epoch, sequence, timestamp_ns,
               origins, endpoints, hits, localization_confidence, provenance=None):
        # epoch is a coordinator-persisted monotonic session generation, not a
        # raw simulator counter that might restart at zero after a process exit.
        # timestamp_ns is the acquisition clock within that generation.
        if not isinstance(capture_id, str) or not 1 <= len(capture_id) <= 256:
            raise ValueError('Capture ID must be a short nonempty string')
        if any(type(x) is not int or not 0 <= x < 2**63 for x in (epoch, sequence, timestamp_ns)):
            raise ValueError('Epoch, sequence, timestamp_ns must be nonnegative integers')
        if not math.isfinite(localization_confidence) or not 0 <= localization_confidence <= 1:
            raise ValueError('Confidence must be finite in [0,1]')
        endpoints = np.asarray(endpoints, dtype=float)
        origins = np.asarray(origins, dtype=float)
        hits = np.asarray(hits, dtype=bool)
        if endpoints.ndim != 2 or endpoints.shape[1:] != (3,) or not 0 < len(endpoints) <= self.config['max_rays']:
            raise ValueError('Endpoints must be bounded Nx3 rays')
        if origins.shape == (3,):
            origins = np.broadcast_to(origins, endpoints.shape)
        if origins.shape != endpoints.shape or hits.shape != (len(endpoints),):
            raise ValueError('Ray origins/hits must match endpoints')
        starts, ends = origins[hits], endpoints[hits]
        if not np.isfinite(starts).all() or not np.isfinite(ends).all():
            raise ValueError('Measured hits must have finite ray coordinates')
        if len(ends) and (np.max(np.abs(np.concatenate([starts,ends]))) > 1000 or
                          np.max(np.linalg.norm(ends-starts, axis=1)) > self.config['max_ray_length']):
            raise ValueError('Ray coordinate/length limit exceeded')
        if len(ends) and np.max(np.abs(np.floor(ends/self.config['voxel_size'])-
                                       np.floor(starts/self.config['voxel_size'])).sum(axis=1)) > self.config['max_ray_voxels']:
            raise ValueError('Ray voxel traversal budget exceeded')
        if len(_json(provenance or {}).encode()) > 16*1024:
            raise ValueError('Capture provenance exceeds 16 KiB')
        digest = _hash(dict(capture_id=capture_id, epoch=epoch, sequence=sequence,
                            timestamp_ns=timestamp_ns, origins=starts.tolist(), endpoints=ends.tolist(),
                            confidence=localization_confidence, provenance=provenance or {}))
        def apply():
            room = self._room(room_id)
            previous = self.db.execute('SELECT digest,result FROM captures WHERE room=? AND id=?', (room_id,capture_id)).fetchone()
            if previous:
                if previous['digest'] != digest:
                    raise ValueError('Capture ID reused with different observation')
                return {**self._unpack_result(previous['result']), 'duplicate': True}
            if room['epoch'] is not None and (epoch < room['epoch'] or
                (epoch == room['epoch'] and (sequence <= room['sequence'] or timestamp_ns <= room['timestamp_ns']))):
                raise ObservationOrderError('Stale or reordered observation')
            if localization_confidence < self.config['min_confidence']:
                return dict(room_id=room_id, revision=room['revision'], events=[], reason='localization_not_confident')
            if room['epoch'] is not None and epoch != room['epoch']:
                self.db.execute('DELETE FROM pending WHERE room=?', (room_id,))
            existing = {(r['layer'],r['x'],r['y'],r['z']) for r in self.db.execute('SELECT * FROM cells WHERE room=?', (room_id,))}
            pending_keys = {(r['layer'],r['x'],r['y'],r['z']) for r in self.db.execute('SELECT * FROM pending WHERE room=?', (room_id,))}
            free_candidates = {key for key in existing | pending_keys if key[0] == 'furniture'}
            observations = {}
            for origin, endpoint in zip(starts, ends):
                voxel = self._voxel(endpoint)
                layer = 'structure' if endpoint[2] >= self.config['structure_height'] or endpoint[2] <= self.config['floor_height'] else 'furniture'
                # Structure can grow after acceptance, but no ray ever removes
                # structure and accepted localization anchors remain unchanged.
                observations[(layer,*voxel)] = (1,origin)
                for free in self._ray_cells(origin, endpoint) if free_candidates else ():
                    key = ('furniture',*free)
                    if key in free_candidates and key not in observations:
                        observations[key] = (0,origin)
            operations = []
            for key, (desired, origin) in sorted(observations.items()):
                present = key in existing
                rowkey = (room_id,*key)
                if bool(desired) == present:
                    self.db.execute('DELETE FROM pending WHERE room=? AND layer=? AND x=? AND y=? AND z=?', rowkey)
                    continue
                pending = self.db.execute('SELECT desired,evidence FROM pending WHERE room=? AND layer=? AND x=? AND y=? AND z=?', rowkey).fetchone()
                evidence = json.loads(pending['evidence']) if pending and pending['desired'] == desired else []
                distinct = all(np.linalg.norm(origin-np.asarray(e['origin'])) >= self.config['view_separation_m']
                               and timestamp_ns-e['timestamp_ns'] >= self.config['min_time_separation_ns'] for e in evidence)
                if distinct:
                    evidence.append(dict(capture_id=capture_id, epoch=epoch, sequence=sequence,
                                         timestamp_ns=timestamp_ns, origin=origin.tolist()))
                if len(evidence) >= self.config['min_views']:
                    if desired:
                        self.db.execute('INSERT INTO cells VALUES (?,?,?,?,?)', rowkey)
                    else:
                        self.db.execute('DELETE FROM cells WHERE room=? AND layer=? AND x=? AND y=? AND z=?', rowkey)
                    self.db.execute('DELETE FROM pending WHERE room=? AND layer=? AND x=? AND y=? AND z=?', rowkey)
                    operations.append(dict(action='occupied' if desired else 'free', layer=key[0], voxel=list(key[1:]), evidence=evidence))
                else:
                    self.db.execute('INSERT OR REPLACE INTO pending VALUES (?,?,?,?,?,?,?)', (*rowkey,desired,_json(evidence)))
            events = self._events(room_id, 'measured_update', operations, provenance=provenance or {}) if operations else []
            revision = events[-1]['hash'] if events else room['revision']
            result = dict(room_id=room_id, revision=revision, events=events, duplicate=False,
                          occupied=sum(o['action']=='occupied' for o in operations),
                          removed=sum(o['action']=='free' for o in operations))
            self.db.execute('UPDATE rooms SET epoch=?,sequence=?,timestamp_ns=? WHERE id=?', (epoch,sequence,timestamp_ns,room_id))
            self.db.execute('INSERT INTO captures VALUES (?,?,?,?)', (room_id,capture_id,digest,self._pack_result(result)))
            # This is a bounded idempotency cache, not revision history. Once a
            # capture leaves the cache, exact replays fail the monotonic cursor
            # check above. Callers must never recycle IDs with newer timestamps.
            self._trim_capture_cache()
            return result
        return self._transaction(apply)

    def merge_rooms(self, source_id, target_id, transform, *, provenance, trusted=False, replay_observations=None):
        """Atomically reconcile frames and optionally replay measured rays.

        Replay dictionaries contain ingest keyword arguments in target coordinates,
        in chronological order. Replay replaces all direct voxel-cell transfer.
        Any failure rolls back observations, revisions, cache eviction and aliasing.
        """
        transform = np.asarray(transform, dtype=float)
        if not trusted or not provenance:
            raise ValueError('Merge requires an explicitly trusted transform and provenance')
        if source_id == target_id or transform.shape != (4,4) or not np.isfinite(transform).all():
            raise ValueError('Invalid room merge transform')
        rotation = transform[:3,:3]
        if not np.allclose(transform[3], [0,0,0,1]) or not np.allclose(rotation.T@rotation, np.eye(3), atol=1e-6) or not np.isclose(np.linalg.det(rotation),1):
            raise ValueError('Merge transform must be rigid and orientation preserving')
        replay = None
        if replay_observations is not None:
            if not isinstance(replay_observations, (list,tuple)) or len(replay_observations) > 32:
                raise ValueError('Merge replay requires at most 32 observation dictionaries')
            required = {'capture_id','epoch','sequence','timestamp_ns','origins','endpoints','hits','localization_confidence'}
            def plain(value):
                if isinstance(value, np.ndarray):
                    return value.tolist()
                if isinstance(value, np.generic):
                    return value.item()
                if isinstance(value, dict):
                    return {k:plain(v) for k,v in value.items()}
                if isinstance(value, (list,tuple)):
                    return [plain(v) for v in value]
                return value
            replay = []
            previous_clock = None
            for observation in replay_observations:
                if not isinstance(observation,dict) or not required.issubset(observation) or set(observation)-required-{'provenance'}:
                    raise ValueError('Merge replay dictionaries must match ingest keyword arguments')
                endpoints = np.asarray(observation['endpoints'])
                if endpoints.ndim != 2 or endpoints.shape[1:] != (3,) or not 1 <= len(endpoints) <= self.config['max_rays']:
                    raise ValueError('Merge replay exceeds ray budget')
                clock = tuple(observation[k] for k in ('epoch','sequence','timestamp_ns'))
                if any(type(v) is not int or not 0 <= v < 2**63 for v in clock):
                    raise ValueError('Invalid replay acquisition order')
                if previous_clock is not None and (clock[0] < previous_clock[0] or
                    (clock[0] == previous_clock[0] and (clock[1] <= previous_clock[1] or clock[2] <= previous_clock[2]))):
                    raise ObservationOrderError('Merge replay must be chronological')
                previous_clock = clock
                replay.append(plain(observation))
        merge_identity = dict(source=source_id, target=target_id, transform=transform.tolist(), provenance=provenance)
        # Preserve existing no-replay merge IDs so upgrades retain idempotency.
        if replay is not None:
            merge_identity['replay_sha256'] = _hash(replay)
        merge_digest = _hash(merge_identity)
        def merge():
            previous = self.db.execute('SELECT result FROM merges WHERE digest=?', (merge_digest,)).fetchone()
            if previous:
                return {**self._unpack_result(previous[0]), 'duplicate': True}
            source, target = self._room(source_id), self._room(target_id)
            replay_events = []
            for observation in replay or []:
                result = self.ingest(target_id, **observation)
                if result.get('reason') == 'localization_not_confident':
                    raise ValueError('Merge replay requires confident localization for every observation')
                replay_events.extend(result['events'])
            operations = []
            source_cells = (self.db.execute('SELECT layer,x,y,z FROM cells WHERE room=?', (source_id,)).fetchall()
                            if replay is None else [])
            for row in source_cells:
                # A trusted merge may add structure, never change frozen anchors.
                point = (np.array([row[k] for k in ('x','y','z')])+.5)*self.config['voxel_size']
                voxel = self._voxel(rotation@point+transform[:3,3])
                changed = self.db.execute('INSERT OR IGNORE INTO cells VALUES (?,?,?,?,?)', (target_id,row['layer'],*voxel)).rowcount
                if changed:
                    operations.append(dict(action='occupied', layer=row['layer'], voxel=list(voxel), evidence=[]))
            details = dict(provenance=provenance, source_room=source_id, source_revision=source['revision'],
                           target_revision=target['revision'], source_to_target=transform.tolist(), trusted=True,
                           replay_capture_ids=[o['capture_id'] for o in replay] if replay is not None else [],
                           furniture_transfer='measured_ray_replay' if replay is not None else 'confirmed_cells',
                           structure_transfer='measured_ray_replay' if replay is not None else 'confirmed_cells',
                           transfer_scope='bounded_measured_replay_source_history_retained' if replay is not None else 'confirmed_cells_trusted_transform',
                           replay_sha256=merge_identity.get('replay_sha256'))
            events = self._events(target_id, 'trusted_merge', operations, provenance=details)
            source_events = self._events(source_id, 'merged_into', [], provenance={**details, 'target_room':target_id, 'result_revision':events[-1]['hash']})
            self.db.execute('UPDATE rooms SET merged_into=? WHERE id=?', (target_id,source_id))
            self.db.execute('DELETE FROM pending WHERE room=?', (source_id,))
            result = dict(room_id=target_id, revision=events[-1]['hash'], events=replay_events+events+source_events, duplicate=False)
            self.db.execute('INSERT INTO merges VALUES (?,?)', (merge_digest,self._pack_result(result)))
            return result
        return self._transaction(merge)
