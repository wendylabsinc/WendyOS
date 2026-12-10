"""Evidence gates, visibility, durable revisions and explicit frame merges."""
import json

import numpy as np
import pytest

from g1_sim.map_store import MapBudgetError, MapStore, ObservationOrderError, _hash


def observe(store, room, sequence, x=1.025, origin_x=-1., z=.725, confidence=1., hit=True, epoch=0, capture_id=None):
    return store.ingest(room, capture_id=capture_id or f'{room}-{epoch}-{sequence}', epoch=epoch,
                        sequence=sequence, timestamp_ns=sequence*1_000_000_000,
                        origins=[origin_x,.025,z], endpoints=[[x,.025,z]], hits=[hit],
                        localization_confidence=confidence)


def establish(store, room, x=1.025, z=.725, start=1):
    for i, origin in enumerate([-1.,-1.3,-1.6], start):
        result = observe(store, room, i, x, origin, z)
    return result


@pytest.mark.parametrize('translation', [.15,.30])
def test_moved_desk_surface_is_replaced_only_after_independent_ray_evidence(tmp_path, translation):
    with MapStore(tmp_path) as store:
        room = store.create_room('room')
        initial = establish(store, room)
        assert initial['occupied'] == 1
        old = store.snapshot(room)['furniture']
        # These horizontal rays hit a tabletop front face at 72.5 cm height.
        # Moving the face exposes its previous voxel to measured free space.
        first = observe(store, room, 4, 1.025+translation, -1.)
        assert first['events'] == []
        assert store.snapshot(room)['furniture'] == old
        observe(store, room, 5, 1.025+translation, -1.3)
        final = observe(store, room, 6, 1.025+translation, -1.6)
        assert final['occupied'] == final['removed'] == 1
        new = store.snapshot(room)['furniture']
        assert len(new) == 1
        assert new[0][0]-old[0][0] == pytest.approx(translation)
        ops = final['events'][0]['operations']
        assert {o['action'] for o in ops} == {'free','occupied'}
        assert all(len(o['evidence']) == 3 for o in ops)
        assert final['events'][0]['changed_region_m'] is not None


def test_transient_can_same_view_and_occlusion_never_erase(tmp_path):
    with MapStore(tmp_path) as store:
        room = store.create_room('room')
        establish(store, room)
        original = store.snapshot(room)['furniture']
        # A closer can occludes the desk. A single view cannot add it and free
        # evidence stops at that return, so it cannot clear the desk behind it.
        for seq in range(4,8):
            observe(store, room, seq, .525, -1.)
        assert store.snapshot(room)['furniture'] == original
        for seq, origin in enumerate([-1.,-1.3,-1.6],8):
            observe(store, room, seq, 2.025, origin, hit=False)
        assert store.snapshot(room)['furniture'] == original
        # A clean desk return invalidates the tentative can through free space.
        observe(store, room, 11, 1.025, -1.)
        assert store.db.execute('SELECT COUNT(*) FROM pending').fetchone()[0] == 0


def test_frozen_structure_confidence_epoch_order_and_duplicate(tmp_path):
    with MapStore(tmp_path) as store:
        room = store.create_room('room')
        establish(store, room, z=2.025)
        accepted = store.accept_room(room, {'decision':'three independent captures'})
        fixed = store.snapshot(room)['structure']
        assert accepted['events'][0]['kind'] == 'accept_structure'
        assert store.accept_room(room)['events'] == []
        result = observe(store, room, 4, 3.025, -1., z=2.025)
        assert result['events'] == []
        assert store.snapshot(room)['structure'] == fixed
        duplicate = observe(store, room, 4, 3.025, -1., z=2.025)
        assert duplicate['duplicate'] is True
        with pytest.raises(ValueError, match='different observation'):
            observe(store, room, 4, 4.025, -1., z=2.025)
        with pytest.raises(ObservationOrderError):
            observe(store, room, 3, capture_id='reordered')
        assert observe(store, room, 5, confidence=.2)['reason'] == 'localization_not_confident'
        assert not store.snapshot(room)['furniture']
        observe(store, room, 5)
        observe(store, room, 1, epoch=1, origin_x=-1.3)
        observe(store, room, 2, epoch=1, origin_x=-1.6)
        # Epoch reset discarded pending evidence, so only 2 views exist.
        assert not store.snapshot(room)['furniture']
        with pytest.raises(ObservationOrderError):
            observe(store, room, 100, epoch=0)


def test_restart_hash_chain_idempotent_replay_and_atomic_failure(tmp_path, monkeypatch):
    with MapStore(tmp_path) as store:
        room = store.create_room('room')
        observe(store, room, 1)
        observe(store, room, 2, origin_x=-1.3)
    with MapStore(tmp_path) as store:
        actual_events = store._events
        def fail_after_writing(*args, **kwargs):
            actual_events(*args, **kwargs)
            raise RuntimeError('simulated interruption before commit')
        monkeypatch.setattr(store, '_events', fail_after_writing)
        with pytest.raises(RuntimeError):
            observe(store, room, 3, origin_x=-1.6)
    with MapStore(tmp_path) as store:
        assert not store.snapshot(room)['furniture']
        completed = observe(store, room, 3, origin_x=-1.6)
        assert completed['occupied'] == 1
        assert observe(store, room, 3, origin_x=-1.6)['duplicate']
        events = store.history(room)
        assert len(events) == 2
        assert events[0]['parent'] is None
        assert events[1]['parent'] == events[0]['hash']
        for event in events:
            assert _hash({k:v for k,v in event.items() if k != 'hash'}) == event['hash']
        assert store.history(room, after_revision=events[0]['hash']) == [events[1]]
        assert store.list_rooms() == [room]
        with pytest.raises(Exception, match='immutable'):
            store.db.execute('DELETE FROM revisions')


def test_budgets_reject_entire_capture_and_events_are_chunked(tmp_path):
    with MapStore(tmp_path/'limited', max_pending=1) as store:
        room = store.create_room('room')
        with pytest.raises(MapBudgetError):
            store.ingest(room, capture_id='large', epoch=0, sequence=1, timestamp_ns=1,
                         origins=[-1,0,.7], endpoints=[[1,0,.7],[1,.2,.7]], hits=[True,True], localization_confidence=1.)
        assert store.db.execute('SELECT COUNT(*) FROM captures').fetchone()[0] == 0
        assert store.db.execute('SELECT COUNT(*) FROM pending').fetchone()[0] == 0
    with MapStore(tmp_path/'chunks', max_event_bytes=4096) as store:
        room = store.create_room('room')
        endpoints = [[1.025,.025+i*.1,.725] for i in range(30)]
        for seq, origin in enumerate([-1.,-1.3,-1.6],1):
            result = store.ingest(room, capture_id=str(seq), epoch=0, sequence=seq, timestamp_ns=seq*10**9,
                                  origins=[origin,.025,.725], endpoints=endpoints, hits=[True]*30, localization_confidence=1.)
        assert len(result['events']) > 1
        assert all(len(json.dumps(e,sort_keys=True,separators=(',',':')).encode()) <= 4096 for e in result['events'])
        assert len(store.snapshot(room)['furniture']) == 30


def test_explicit_merge_is_rigid_provenanced_and_retry_safe(tmp_path):
    with MapStore(tmp_path) as store:
        source, target = store.create_room('source'), store.create_room('target')
        establish(store, source)
        transform = np.eye(4)
        transform[0,3] = 2
        with pytest.raises(ValueError, match='trusted'):
            store.merge_rooms(source,target,transform,provenance={'operator':'test'})
        result = store.merge_rooms(source,target,transform,provenance={'operator':'test'},trusted=True)
        assert store.snapshot(target)['furniture'][0][0] == pytest.approx(3.025)
        assert result['events'][0]['provenance']['source_revision']
        assert store.merge_rooms(source,target,transform,provenance={'operator':'test'},trusted=True)['duplicate']
        assert store.list_rooms() == [target]
        assert store.list_rooms(include_merged=True) == [source,target]
        assert store.history(source)[-1]['kind'] == 'merged_into'


def test_process_crash_leaves_no_partial_revision_or_occupancy(tmp_path):
    import subprocess
    import sys
    with MapStore(tmp_path) as store:
        room = store.create_room('room')
        observe(store, room, 1)
        observe(store, room, 2, origin_x=-1.3)
    code = '''
import os,sys
from g1_sim.map_store import MapStore
store=MapStore(sys.argv[1])
write=store._events
def crash(*a,**kw):
    write(*a,**kw)
    os._exit(17)
store._events=crash
store.ingest('room',capture_id='room-0-3',epoch=0,sequence=3,timestamp_ns=3000000000,
             origins=[-1.6,.025,.725],endpoints=[[1.025,.025,.725]],hits=[True],localization_confidence=1.)
'''
    crashed = subprocess.run([sys.executable,'-c',code,str(tmp_path)], capture_output=True)
    assert crashed.returncode == 17, crashed.stderr.decode()
    with MapStore(tmp_path) as store:
        assert store.snapshot('room')['furniture'] == []
        assert len(store.history('room')) == 1
        assert observe(store,'room',3,origin_x=-1.6)['occupied'] == 1
        assert len(store.history('room')) == 2


def test_accepted_map_expands_without_changing_localization_anchors(tmp_path):
    with MapStore(tmp_path) as store:
        room = store.create_room('room')
        establish(store, room, z=2.025)
        store.accept_room(room)
        accepted = store.snapshot(room)
        assert accepted['localization_structure'] == accepted['structure']
        assert len(accepted['structure']) == 1
        establish(store, room, x=3.025, z=2.025, start=4)
        expanded = store.snapshot(room)
        assert len(expanded['structure']) == 2
        assert expanded['localization_structure'] == accepted['localization_structure']
        assert expanded['localization_revision'] == accepted['localization_revision']
        # Rays pass through the original structural voxel; structure is never
        # erased by furniture free-space evidence.
        assert accepted['structure'][0] in expanded['structure']
    with MapStore(tmp_path) as reopened:
        assert reopened.snapshot(room) == expanded
        source = reopened.create_room('extension')
        establish(reopened, source, x=4.025, z=2.025)
        reopened.merge_rooms(source,room,np.eye(4),trusted=True,provenance={'registration':'test'})
        merged = reopened.snapshot(room)
        assert len(merged['structure']) == 3
        assert merged['localization_structure'] == accepted['localization_structure']


def test_exact_measured_anchors_are_frozen_hashed_and_bounded(tmp_path):
    points = [[.123456789, -.314159265, 1.425], [1.777777777, 2.111111111, 2.665]]
    with MapStore(tmp_path) as store:
        room = store.create_room('room')
        establish(store, room, z=2.025)
        for invalid in [[], [[0,0,float('nan')]], [[0,0,1.2]], [[0,0,2.9]],
                        [[1000,0,2]], [[0,0]], [[0,0,2]]*4097]:
            with pytest.raises(ValueError, match='anchors require'):
                store.accept_room(room, localization_structure=invalid)
        accepted = store.accept_room(room, {'supporting_capture_ids':['room-0-1','room-0-2','room-0-3']},
                                     localization_structure=points)
        event = accepted['events'][0]
        assert event['provenance']['localization_anchor']['sha256'] == _hash(points)
        assert event['provenance']['supporting_capture_ids'] == ['room-0-1','room-0-2','room-0-3']
        assert _hash({k:v for k,v in event.items() if k != 'hash'}) == event['hash']
        assert store.snapshot(room)['localization_structure'] == points
        assert store.accept_room(room, localization_structure=points)['events'] == []
        with pytest.raises(ValueError, match='immutable'):
            store.accept_room(room, localization_structure=[[0,0,2]])
        establish(store, room, x=3.025, z=2.025, start=4)
        assert len(store.snapshot(room)['structure']) == 2
        assert store.snapshot(room)['localization_structure'] == points
    with MapStore(tmp_path) as reopened:
        assert reopened.snapshot(room)['localization_structure'] == points
        assert reopened.snapshot(room)['localization_revision'] == event['hash']
        assert event in reopened.history(room)


def test_capture_dedup_stores_hash_references_and_reconstructs_events_after_restart(tmp_path):
    with MapStore(tmp_path) as store:
        room = store.create_room('room')
        result = establish(store, room)
        row = store.db.execute('SELECT result FROM captures WHERE room=? AND id=?', (room,'room-0-3')).fetchone()
        compact = json.loads(row[0])
        assert 'events' not in compact
        assert compact['event_hashes'] == [event['hash'] for event in result['events']]
        assert len(row[0]) < len(json.dumps(result))/2
        history_before = store.history(room)
    with MapStore(tmp_path) as reopened:
        retry = observe(reopened, room, 3, origin_x=-1.6)
        assert retry == {**result, 'duplicate':True}
        assert reopened.history(room) == history_before
        assert reopened.stats()['usage']['captures'] == 3


def test_capture_cache_eviction_preserves_history_and_rejects_old_replay(tmp_path):
    with MapStore(tmp_path, max_captures=2) as store:
        room = store.create_room('room')
        initial = store.stats()
        assert initial['state'] == 'available'
        assert initial['remaining']['captures'] == 2
        observe(store,room,1)
        observe(store,room,2,origin_x=-1.3)
        full = store.stats()
        assert full['state'] == 'available'
        assert full['capture_cache']['at_capacity']
        history = store.history(room)
        observe(store,room,3,origin_x=-1.6)
        assert store.history(room)[:len(history)] == history
        assert store.snapshot(room)['furniture']
        with pytest.raises(ObservationOrderError):
            observe(store,room,1)
        assert observe(store,room,3,origin_x=-1.6)['duplicate']
        for seq in range(4,12):
            observe(store,room,seq)
        stats = store.stats()
        assert stats['usage']['captures'] == 2
        assert stats['capture_cache']['evicted'] == 9
        assert stats['state'] == 'available'
        assert stats['database']['allocated_bytes'] <= stats['database']['max_bytes']
        immutable_history = store.history(room)
    with MapStore(tmp_path) as reopened:
        assert reopened.history(room) == immutable_history
        assert reopened.stats()['capture_cache']['evicted'] == 9
        with pytest.raises(ObservationOrderError):
            observe(reopened,room,1)


def test_hard_capacity_status_rejects_changes_without_pruning_history(tmp_path):
    with MapStore(tmp_path, max_revisions=2) as store:
        room = store.create_room('room')
        establish(store,room)
        assert store.stats()['state'] == 'at_capacity'
        history = store.history(room)
        observe(store,room,4,x=2.025)
        observe(store,room,5,x=2.025,origin_x=-1.3)
        with pytest.raises(MapBudgetError,match='max_revisions'):
            observe(store,room,6,x=2.025,origin_x=-1.6)
        assert store.history(room) == history
        assert len(store.snapshot(room)['furniture']) == 1


def replay_views(start=4):
    return [dict(capture_id=f'replay-{seq}',epoch=0,sequence=seq,timestamp_ns=seq*10**9,
                 origins=np.array([origin,.025,.725]),endpoints=np.array([[1.325,.025,.725]]),
                 hits=np.array([True]),localization_confidence=1.,provenance={'registration':'measured'})
            for seq,origin in enumerate([-1.,-1.3,-1.6],start)]


def test_merge_replays_rays_without_requantized_furniture_or_structure(tmp_path):
    with MapStore(tmp_path) as store:
        source,target = store.create_room('source'),store.create_room('target')
        establish(store,target)
        establish(store,source,x=4.025)  # must not become a target ghost cell
        establish(store,target,x=2.025,z=2.025,start=4)
        establish(store,source,x=4.025,z=2.025,start=4)
        store.accept_room(target)
        before = store.snapshot(target)
        replay = replay_views(start=7)
        result = store.merge_rooms(source,target,np.eye(4),trusted=True,
                                   provenance={'registration':'test'},replay_observations=replay)
        np.testing.assert_allclose(store.snapshot(target)['furniture'], [[1.325,.025,.725]], rtol=0, atol=1e-12)
        actions = {op['action'] for event in result['events'] for op in event['operations']}
        assert {'occupied','free'} <= actions
        assert store.history(source)[-1]['kind'] == 'merged_into'
        details = store.history(target)[-1]['provenance']
        assert details['furniture_transfer'] == details['structure_transfer'] == 'measured_ray_replay'
        assert details['transfer_scope'] == 'bounded_measured_replay_source_history_retained'
        assert store.snapshot(target)['structure'] == before['structure']
        assert store.snapshot(target)['localization_structure'] == before['localization_structure']
        assert store.history(source)[-2]['operations']  # source evidence remains archived
        history = store.history(target)
        assert store.merge_rooms(source,target,np.eye(4),trusted=True,
                                 provenance={'registration':'test'},replay_observations=replay)['duplicate']
        assert store.history(target) == history


def test_merge_replay_failure_rolls_back_alias_cells_revisions_and_cache(tmp_path, monkeypatch):
    with MapStore(tmp_path,max_captures=3) as store:
        source,target = store.create_room('source'),store.create_room('target')
        establish(store,target)
        establish(store,source,x=4.025)
        before = {room:(store.snapshot(room),store.history(room)) for room in (source,target)}
        usage_before = store.stats()['usage']
        evictions_before = store.stats()['capture_cache']['evicted']
        original = store.ingest
        calls = []
        def fail_after_update(*a,**kw):
            result = original(*a,**kw)
            calls.append(result)
            if len(calls) == 3:
                assert result['occupied'] == result['removed'] == 1
                raise RuntimeError('injected replay failure after changing target')
            return result
        monkeypatch.setattr(store,'ingest',fail_after_update)
        with pytest.raises(RuntimeError,match='injected'):
            store.merge_rooms(source,target,np.eye(4),trusted=True,
                              provenance={'registration':'test'},replay_observations=replay_views())
        assert store.list_rooms() == [source,target]
        for room in (source,target):
            assert (store.snapshot(room),store.history(room)) == before[room]
        assert store.stats()['usage'] == usage_before
        assert store.stats()['capture_cache']['evicted'] == evictions_before
        assert store.db.execute('SELECT COUNT(*) FROM merges').fetchone()[0] == 0


def test_merge_replay_requires_bounded_chronological_buffer(tmp_path):
    with MapStore(tmp_path) as store:
        source,target = store.create_room('source'),store.create_room('target')
        with pytest.raises(ObservationOrderError):
            store.merge_rooms(source,target,np.eye(4),trusted=True,provenance={'test':True},
                              replay_observations=list(reversed(replay_views())))
        with pytest.raises(ValueError,match='32'):
            store.merge_rooms(source,target,np.eye(4),trusted=True,provenance={'test':True},
                              replay_observations=replay_views()*11)
        assert store.list_rooms() == [source,target]
