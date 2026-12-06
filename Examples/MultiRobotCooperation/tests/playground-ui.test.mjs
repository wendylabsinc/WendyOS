import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';
import {test} from 'node:test';

// Import only the pure helpers. No DOM, WebGL or browser automation is used.
const source = await readFile(new URL('../playground/static/app.js', import.meta.url), 'utf8');
const {ResponseBarrier, controlState, selectedRobots, suggestions, defaultName, taskReceipts} = await import(`data:text/javascript;base64,${Buffer.from(source).toString('base64')}`);
const state = {generation: 'generation-1', can_edit: true, robots: {a: {id: 'a', name: 'Rover', kind: 'go2'}, b: {id: 'b', name: 'Scout', kind: 'drone'}}, prompt_jobs: []};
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
