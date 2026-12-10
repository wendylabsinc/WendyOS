import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';
import {test} from 'node:test';

// Import only the pure helpers. No DOM, WebGL or browser automation is used.
const source = await readFile(new URL('../playground/static/app.js', import.meta.url), 'utf8');
const {ResponseBarrier, controlState, selectedRobots, suggestions, defaultName, taskReceipts, landmarkChoices, navigationDraft, placeLabels} = await import(`data:text/javascript;base64,${Buffer.from(source).toString('base64')}`);
const state = {generation: 'generation-1', can_edit: true, robots: {a: {id: 'a', name: 'Rover', kind: 'go2', capabilities: ['observe', 'navigate', 'approach_peer', 'form_triangle']}, b: {id: 'b', name: 'Scout', kind: 'drone', capabilities: ['observe', 'navigate', 'takeoff', 'approach_peer', 'form_triangle']}}, prompt_jobs: []};
const options = {selection: new Set(['a']), connected: true, token: 'bootstrap-token', maxRobots: 6, prompt: 'observe'};

test('Stop invalidates both late prompt responses and in-flight snapshots', async () => {
  const barrier = new ResponseBarrier();
  const prompt = barrier.capture(), snapshot = barrier.capture();
  barrier.invalidate();
  assert.equal(barrier.accepts(prompt), false);
  assert.equal(barrier.accepts(snapshot), false);
  // Stop confirmation starts another boundary before the fresh read.
  const whileStopping = barrier.capture();
  barrier.invalidate();
  assert.equal(barrier.accepts(whileStopping), false);
  assert.equal(barrier.accepts(barrier.capture()), true);
  assert.equal(controlState(state, {...options, stopBusy: true}).send, false);
  assert.equal(controlState(state, {...options, stopUnconfirmed: true}).send, false);
  assert.equal(controlState(state, {...options, connected: false}).send, false);
});

test('scene editing waits for planning, active tasks and airborne cleanup', () => {
  assert.equal(controlState(state, options).edit, true);
  for (const status of ['planning', 'running']) {
    const active = {...state, prompt_jobs: [{status, robot_ids: ['b']}]};
    assert.equal(controlState(active, options).edit, false);
    assert.equal(controlState(active, {...options, selection: new Set(['b'])}).send, false);
  }
  assert.equal(controlState({...state, can_edit: false}, options).edit, false);
  assert.equal(controlState({...state, can_edit: undefined}, options).edit, false);
  assert.equal(controlState(state, {...options, pendingJobs: [{status: 'planning', robot_ids: ['a']}]}).send, false);
  assert.equal(controlState(state, {...options, maxRobots: 2}).spawn, false);
  assert.equal(controlState(state, {...options, selection: new Set(['a', 'b'])}).remove, false);
});

test('selection cannot carry a deleted robot into the next generation', () => {
  assert.deepEqual(selectedRobots(state, new Set(['a', 'removed'])), ['a']);
  assert.equal(controlState(state, {...options, selection: new Set(['removed'])}).send, false);
  assert.equal(controlState(null, options).send, false);
});

test('optional names produce a distinct name accepted by the runtime', () => {
  assert.equal(defaultName('go2', {}), 'Go2 1');
  assert.equal(defaultName('go2', {a: {name: 'Go2 1'}, b: {name: 'GO2 2'}}), 'Go2 3');
  assert.equal(defaultName('drone', {a: {name: 'Drone 1'}, b: {name: 'Go2 2'}}), 'Drone 2');
});

test('suggestions resolve current scene names and exact command IDs', () => {
  const context = {robots: Object.values(state.robots), landmarks: [{id: 'loading_bay', label: 'Loading bay'}]};
  const commands = suggestions(context, ['a'], true);
  assert.deepEqual(commands[0], {label: 'Report position', prompt: 'observe'});
  assert(commands.some(value => value.prompt === 'go to loading_bay' || value.prompt === 'Go to loading_bay'));
  assert(commands.some(value => value.prompt === 'approach b'));
  const model = suggestions(context, ['a'], false);
  assert.deepEqual(model[0], {label: 'Report position', prompt: 'Observe and report your current estimated position'});
  assert(model.some(value => value.prompt.includes('Loading bay')));
  assert(model.some(value => value.prompt.includes('Scout')));
  assert(!suggestions({robots: [], landmarks: []}, [], true).some(value => value.prompt.includes('go to')));
  assert(suggestions(context, ['b'], true).some(value => value.prompt === 'take off'));
  assert(!suggestions(context, ['a', 'b'], true).some(value => value.prompt === 'take off'));
  const twoDrones = {...context, robots: [...context.robots, {id: 'c', name: 'Air 2', kind: 'drone'}]};
  assert.deepEqual(suggestions(twoDrones, ['b', 'c'], true), [{label: 'Report position', prompt: 'observe'}]);
});

test('observation receipts use only the requested robot estimate from the task result', () => {
  const task = {action: 'observe', robot_id: 'a', result: {robots: [
    {id: 'a', estimate: {available: true, position_m: [1.234, -.5, .32], confidence: .91}},
    {id: 'b', estimate: {available: true, position_m: [99, 99, 99]}},
  ]}};
  assert.deepEqual(taskReceipts(task), ['Estimated position at observation: (1.23, -0.50, 0.32) m. Fit score 0.91.']);
  task.result.robots[0].estimate.available = false;
  assert.deepEqual(taskReceipts(task), ['Estimated position at observation: unknown.']);
  assert.deepEqual(taskReceipts({...task, robot_id: 'missing'}), ['Estimated position at observation: unknown.']);
  task.result.robots[0].estimate = {available: true, position_m: [1, NaN, 0]};
  assert.deepEqual(taskReceipts(task), ['Estimated position at observation: unknown.']);
  assert.deepEqual(taskReceipts({action: 'observe', phase: 'observed'}), []);
});

test('motion receipts never infer arrival or landing from a phase or proposal', () => {
  assert.deepEqual(taskReceipts({action: 'navigate', phase: 'arrived', distance_m: .2}), []);
  assert.deepEqual(taskReceipts({action: 'navigate', result: {distance_m: .234, arrived: true}}), ['Reported distance to target: 0.23 m.']);
  assert.deepEqual(taskReceipts({action: 'land', phase: 'landed', result: {landed: false}}), []);
  assert.deepEqual(taskReceipts({action: 'land', state: 'failed', result: {landed: true}}), ['Landed.']);
  assert.deepEqual(taskReceipts({result: {distance_m: Infinity, landed: 'true'}}), []);
});

test('landmark choices require a real scene object and finite authored geometry', () => {
  const bench = {id: 'north_bench', label: 'North bench', position_m: [-1.4, 2.65, .65], half_size_m: [1.05, .13, .65], geom_names: ['north_bench'], color: '#d4a84b'};
  const scene = {geoms: [{name: 'north_bench'}], landmarks: [bench, {...bench}, {...bench, id: 'invented_wall', geom_names: ['invented_wall']}, {...bench, id: 'bad_pose', position_m: [NaN, 0, 0]}]};
  assert.deepEqual(landmarkChoices(scene), [bench]);
  assert.deepEqual(landmarkChoices({geoms: scene.geoms}, {landmarks: [bench]}), [bench]);
  assert.deepEqual(landmarkChoices({geoms: scene.geoms, landmarks: []}, {landmarks: [bench]}), []);
  assert.deepEqual(landmarkChoices({geoms: []}, {landmarks: [bench]}), []);
});

test('landmark navigation drafts use current names or exact IDs without coordinates', () => {
  const landmarks = [{id: 'north_bench', label: 'North bench'}, {id: 'west_pillar', label: 'West pillar'}];
  const before = JSON.stringify(landmarks);
  assert.equal(navigationDraft(landmarks, 'west_pillar', false), 'Go to West pillar.');
  assert.equal(navigationDraft(landmarks, 'west_pillar', true), 'Go to west_pillar');
  assert.equal(navigationDraft(landmarks, 'removed_destination', true), null);
  assert.equal(JSON.stringify(landmarks), before);
});

test('scene labels avoid collisions at narrow widths with robot priority', () => {
  const items = Array.from({length: 8}, (_, index) => ({id: String(index), x: 160, y: 180, width: 105, height: 24, priority: index < 3 ? 0 : 1}));
  const compass = {x: 251, y: 286, width: 77, height: 100};
  const rectangles = placeLabels(items, 340, 430, [compass]);
  assert.equal(rectangles[0].x, 107.5);
  assert.equal(rectangles[0].y, 148);
  const overlaps = (a, b) => a.x < b.x + b.width && a.x + a.width > b.x && a.y < b.y + b.height && a.y + a.height > b.y;
  rectangles.forEach((rect, index) => {
    assert(rect.x >= 8 && rect.x + rect.width <= 332);
    assert(rect.y >= 76 && rect.y + rect.height <= 392);
    assert(!overlaps(rect, compass));
    rectangles.slice(index + 1).forEach(other => assert(!overlaps(rect, other)));
  });
  assert.deepEqual(placeLabels(items, 340, 430, [compass]), rectangles);
  assert(items.every(item => item.x === 160 && item.y === 180));
});

test('relative landing and triangle examples require advertised capabilities', () => {
  const context = {robots: [...Object.values(state.robots), {id: 'c', name: 'Helper', kind: 'go2', capabilities: ['form_triangle']}], landmarks: []};
  assert(suggestions(context, ['b'], true).some(value => value.prompt === 'approach a left 1.8 land'));
  assert(suggestions(context, ['b'], false).some(value => value.prompt === 'Fly 1.8 m to the left of Rover, then land.'));
  assert(suggestions(context, ['a', 'b', 'c'], true).some(value => value.prompt === 'form triangle 1.8'));
  context.robots[2].kind = 'drone';
  assert(!suggestions(context, ['a', 'b', 'c'], true).some(value => value.prompt.startsWith('form triangle')));
  context.robots[1] = {...context.robots[1], capabilities: ['observe']};
  assert(!suggestions(context, ['b'], true).some(value => value.prompt.startsWith('approach')));
});

test('formation and flight receipts show actual errors and pair distances', () => {
  const task = {result: {landed: true, visit: {position_error_m: .021}, relative_placement_error_m: .016, formation: 'triangle', requested_spacing_m: 1.8, spacing_tolerance_m: .4, pair_distances: [{robots: ['a', 'b'], distance_m: 1.79}, {robots: ['a', 'c'], distance_m: 1.92}, {robots: ['b', 'c'], distance_m: 1.76}]}};
  const receipts = taskReceipts(task, id => ({a: 'Rover', b: 'Scout', c: 'Helper'})[id]);
  assert(receipts.includes('Measured visit position error: 0.02 m.'));
  assert(receipts.includes('Measured relative placement error: 0.02 m.'));
  assert(receipts.includes('Measured horizontal distances: Rover / Scout 1.79 m; Rover / Helper 1.92 m; Scout / Helper 1.76 m.'));
  assert(receipts.includes('Allowed spacing error: 0.40 m.'));
  assert.deepEqual(taskReceipts({result: {formation: 'triangle', requested_spacing_m: 1.8, pair_distances: [], visit: {position_error_m: NaN}}}), []);
});
