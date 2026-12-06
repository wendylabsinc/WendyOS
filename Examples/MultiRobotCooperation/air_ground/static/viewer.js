import * as THREE from 'three';
import { OrbitControls } from 'three/addons/controls/OrbitControls.js';

// Every robot/body pose comes directly from MuJoCo. There is deliberately no
// motion extrapolation, tweening or speculative task animation in this view.
const $ = id => document.getElementById(id);
function showViewError(message) {
  $('load-message').hidden = false;
  $('load-message').textContent = `3D view error: ${message}`;
}
window.addEventListener('error', event => showViewError(event.message));
window.addEventListener('unhandledrejection', event => showViewError(event.reason?.message || String(event.reason)));
const host = $('viewport');
const world = new THREE.Scene();
world.background = new THREE.Color('#aebdc3');
world.fog = new THREE.Fog('#aebdc3', 18, 38);
THREE.Object3D.DEFAULT_UP.set(0, 0, 1);
const camera = new THREE.PerspectiveCamera(42, 1, .05, 100);
camera.up.set(0, 0, 1);
let renderer;
try {
  renderer = new THREE.WebGLRenderer({ antialias: true, alpha: false });
} catch (error) {
  $('load-message').textContent = `The 3D view requires WebGL. ${error.message}`;
  throw error;
}
renderer.setPixelRatio(Math.min(window.devicePixelRatio || 1, 2));
renderer.outputColorSpace = THREE.SRGBColorSpace;
renderer.toneMapping = THREE.ACESFilmicToneMapping;
renderer.toneMappingExposure = 1.1;
renderer.shadowMap.enabled = true;
renderer.shadowMap.type = THREE.PCFSoftShadowMap;
host.append(renderer.domElement);
renderer.domElement.setAttribute('aria-label', 'Live measured poses of the aerial Scout and Go2 Inspector in the shared courtyard');
const controls = new OrbitControls(camera, renderer.domElement);
controls.enableDamping = false;
controls.minDistance = 3;
controls.maxDistance = 19;
controls.maxPolarAngle = Math.PI / 2.05;
function overview() {
  camera.position.set(7.6, -9.6, 7.8);
  controls.target.set(0, 0, .5);
  controls.update();
}
overview();
$('camera-reset').addEventListener('click', overview);
world.add(new THREE.HemisphereLight('#d4e8ff', '#394047', 1.7));
const sun = new THREE.DirectionalLight('#fff4df', 2.4);
sun.position.set(-3, -4, 9);
sun.castShadow = true;
sun.shadow.mapSize.set(2048, 2048);
Object.assign(sun.shadow.camera, { left: -6, right: 6, top: 5, bottom: -5, near: .5, far: 20 });
sun.shadow.normalBias = .008;
sun.shadow.bias = -.0001;
world.add(sun);

const bodies = new Map();
const meshes = new Map();
let description = null;
let latest = null;
let lastReceived = 0;
let lastChanged = 0;
let lastPhysicsTime = null;
let lastEpoch = null;
let mission = null;
let missionReceived = 0;
let actionBusy = false;
let lastEventSequence = 0;
let eventTotal = 0;
const agents = new Map();
const labels = ['scout', 'inspector', 'target'].map(id => ({ id, element: $(`label-${id}`) }));
const missionEvidence = new Map();
let lastEvidenceKey = '';
let lastTraceTime = -Infinity;
const tracePoints = [];
const traceGeometry = new THREE.BufferGeometry();
traceGeometry.setAttribute('position', new THREE.Float32BufferAttribute(new Float32Array(400 * 3), 3));
traceGeometry.setDrawRange(0, 0);
const flightTrace = new THREE.Line(traceGeometry, new THREE.LineBasicMaterial({ color: '#237fbd', transparent: true, opacity: .55 }));
flightTrace.frustumCulled = false;
world.add(flightTrace);
const altitudeGeometry = new THREE.BufferGeometry().setFromPoints([new THREE.Vector3(), new THREE.Vector3()]);
const altitudeLine = new THREE.Line(altitudeGeometry, new THREE.LineDashedMaterial({ color: '#237fbd', dashSize: .065, gapSize: .055, transparent: true, opacity: .5 }));
altitudeLine.visible = false;
altitudeLine.frustumCulled = false;
world.add(altitudeLine);
const scoutMarker = new THREE.Mesh(new THREE.RingGeometry(.13, .15, 40), new THREE.MeshBasicMaterial({ color: '#62c8ff', transparent: true, opacity: .8, side: THREE.DoubleSide }));
scoutMarker.visible = false;
world.add(scoutMarker);
const sightlineGeometry = new THREE.BufferGeometry().setFromPoints([new THREE.Vector3(), new THREE.Vector3()]);
const sightline = new THREE.Line(sightlineGeometry, new THREE.LineDashedMaterial({ color: '#ec785b', dashSize: .07, gapSize: .045, transparent: true, opacity: .85 }));
sightline.visible = false;
sightline.frustumCulled = false;
world.add(sightline);

async function request(path, options = {}) {
  const response = await fetch(path, { cache: 'no-store', signal: AbortSignal.timeout(6000), ...options });
  if (!response.ok) {
    const body = await response.text();
    let message = body.slice(0, 300);
    try { message = JSON.parse(body).error || message; } catch (_) { /* plain HTTP error */ }
    throw new Error(`${response.status}: ${message || response.statusText}`);
  }
  return response.json();
}

function geometry(surface) {
  const size = surface.size;
  if (surface.type === 'mesh') return meshes.get(surface.mesh);
  if (surface.type === 'plane') return new THREE.PlaneGeometry(2 * (size[0] || 5), 2 * (size[1] || 4));
  if (surface.type === 'box') return new THREE.BoxGeometry(2 * size[0], 2 * size[1], 2 * size[2]);
  if (surface.type === 'sphere') return new THREE.SphereGeometry(size[0], 24, 16);
  if (surface.type === 'ellipsoid') return new THREE.SphereGeometry(1, 24, 16).scale(...size);
  if (surface.type === 'cylinder') return new THREE.CylinderGeometry(size[0], size[0], 2 * size[1], 24).rotateX(Math.PI / 2);
  if (surface.type === 'capsule') return new THREE.CapsuleGeometry(size[0], 2 * size[1], 8, 16).rotateX(Math.PI / 2);
  throw new Error(`Unsupported scene geometry: ${surface.type}`);
}

function loadScene(scene) {
  description = scene;
  for (const mesh of scene.meshes) {
    const buffer = new THREE.BufferGeometry();
    buffer.setAttribute('position', new THREE.Float32BufferAttribute(mesh.positions, 3));
    buffer.setIndex(mesh.indices);
    buffer.computeVertexNormals();
    meshes.set(mesh.id, buffer);
  }
  for (const body of scene.bodies) {
    const group = new THREE.Group();
    group.name = body.name;
    bodies.set(body.id, group);
    world.add(group);
  }
  for (const surface of scene.geoms) {
    const rgba = surface.rgba;
    const material = new THREE.MeshStandardMaterial({
      color: new THREE.Color(rgba[0], rgba[1], rgba[2]), opacity: rgba[3],
      transparent: rgba[3] < 1, roughness: surface.type === 'mesh' ? .66 : .85,
      metalness: surface.type === 'mesh' ? .12 : 0,
    });
    const item = new THREE.Mesh(geometry(surface), material);
    item.position.fromArray(surface.position);
    item.quaternion.fromArray(surface.quaternion);
    item.castShadow = surface.type !== 'plane';
    item.receiveShadow = true;
    bodies.get(surface.body).add(item);
  }
  const grid = new THREE.GridHelper(8, 16, '#6d8393', '#3c5262');
  grid.rotation.x = Math.PI / 2;
  grid.position.z = .002;
  grid.material.transparent = true;
  grid.material.opacity = .27;
  world.add(grid);
  // Target outline is a static annotation of the scene's measured box.
  if (scene.target) {
    const ring = new THREE.Mesh(new THREE.RingGeometry(.34, .355, 64),
      new THREE.MeshBasicMaterial({ color: '#ff8b76', transparent: true, opacity: .8, side: THREE.DoubleSide }));
    ring.position.set(scene.target.position[0], scene.target.position[1], .006);
    world.add(ring);
  }
  $('load-message').hidden = true;
  refreshEvidence();
}

function applyState(state) {
  const positions = state.body_positions;
  const quaternions = state.body_quaternions_xyzw;
  if (!Array.isArray(positions) || !Array.isArray(quaternions)
      || positions.length !== bodies.size * 3 || quaternions.length !== bodies.size * 4
      || !positions.every(Number.isFinite) || !quaternions.every(Number.isFinite)
      || !Number.isFinite(state.time)) throw new Error('Invalid physics pose snapshot');
  for (const [id, body] of bodies) {
    body.position.fromArray(positions, id * 3);
    body.quaternion.fromArray(quaternions, id * 4);
  }
  const now = performance.now();
  const epochChanged = state.epoch !== lastEpoch;
  if (state.time !== lastPhysicsTime || state.epoch !== lastEpoch) lastChanged = now;
  lastPhysicsTime = state.time;
  lastEpoch = state.epoch;
  lastReceived = now;
  latest = state;
  updateSensors();
  refreshCameraImages();
  $('sim-time').textContent = `${state.time.toFixed(1)} s`;
  const scout = state.robots?.scout;
  if (epochChanged) {
    tracePoints.length = 0;
    traceGeometry.setDrawRange(0, 0);
    lastTraceTime = -Infinity;
    lastEvidenceKey = '';
  }
  if (scout) {
    const height = scout.position[2];
    const landed = scout.landed === true && scout.armed === false;
    $('flight-height').textContent = `${height.toFixed(2)} m`;
    $('height-scout').textContent = `${height.toFixed(2)} m above floor`;
    $('flight-mode').textContent = landed ? 'Landed' : titleCase(state.flight_phase || scout.mode || 'Unknown');
    $('flight-mode').title = `Autopilot mode: ${scout.mode || 'unknown'} · ${scout.armed ? 'armed' : 'disarmed'}`;
    $('label-scout').textContent = `AIR SCOUT · ${height.toFixed(2)} m`;
    scoutMarker.position.set(scout.position[0], scout.position[1], height - .015);
    scoutMarker.visible = true;
    const line = altitudeGeometry.getAttribute('position');
    line.setXYZ(0, scout.position[0], scout.position[1], .015);
    line.setXYZ(1, ...scout.position);
    line.needsUpdate = true;
    altitudeLine.computeLineDistances();
    altitudeLine.visible = height > .08;
    // A trace of received positions, sampled at most 10 Hz. No planned route
    // is drawn, and a reset cannot connect separate simulation epochs.
    if (height > .08 && state.time - lastTraceTime >= .1) {
      tracePoints.push([...scout.position]);
      if (tracePoints.length > 400) tracePoints.shift();
      const points = traceGeometry.getAttribute('position');
      tracePoints.forEach((point, index) => points.setXYZ(index, ...point));
      points.needsUpdate = true;
      traceGeometry.setDrawRange(0, tracePoints.length);
      lastTraceTime = state.time;
    }
  }
  for (const id of ['scout', 'inspector']) {
    const robot = state.robots?.[id];
    if (!robot) continue;
    const estimate = state.sensors?.poses?.[id];
    const display = state.sensor_mode ? (id === 'scout' ? estimate?.position : estimate?.pose) : robot.position;
    $(`position-${id}`).textContent = display ? `${numeric(display[0])}, ${numeric(display[1])} m${state.sensor_mode ? ' est.' : ''}` : 'Estimate unavailable';
    if (state.sensor_mode && id === 'scout') $('height-scout').textContent = display ? `${numeric(display[2])} m estimated height` : 'Estimated height unavailable';
    const task = state.robot_tasks?.[id];
    const taskState = task?.state || task?.status?.state;
    const flight = id === 'scout' && typeof robot.armed === 'boolean' ? ` · ${robot.armed ? 'armed' : 'disarmed'}` : '';
    $(`status-${id}`).textContent = `${titleCase(robot.mode)}${flight}${taskState ? ` · ${titleCase(taskState)}` : ''}`;
  }
  if (state.last_error || state.flight_error) setError('mission-error', String(state.last_error || state.flight_error));
  if (epochChanged) refreshEvidence();
  updateStatus();
  renderView();
}

function titleCase(value) {
  return String(value || '').replace(/^TASK_STATE_/, '').toLowerCase().replaceAll('_', ' ').replaceAll('-', ' ').replace(/^./, c => c.toUpperCase());
}

function setError(id, message) {
  $(id).textContent = message || '';
  $(id).hidden = !message;
}

function missionActive() {
  return mission && !['idle', 'completed', 'succeeded', 'failed', 'cancelled', 'canceled', 'stopped', ''].includes(mission.state || '');
}

function updateControls() {
  const stale = !lastReceived || performance.now() - lastReceived > 2000 || performance.now() - lastChanged > 2000;
  const missionStale = !missionReceived || performance.now() - missionReceived > 4000;
  const scout = latest?.robots?.scout;
  const airborne = !scout || scout.armed !== false || scout.position[2] > .08 || latest?.flight_busy;
  $('start').disabled = actionBusy || stale || missionStale || missionActive() || airborne;
  $('reset').disabled = actionBusy || stale || missionActive() || airborne;
  $('reset-note').textContent = airborne ? 'Waiting for the drone to land and disarm before Reset.' : 'Stop lands the drone and halts the Go2.';
  // Stop remains available even if a polling endpoint or the scene fails.
  $('stop').disabled = false;
}

function showMission(value) {
  mission = value?.mission || value;
  missionReceived = performance.now();
  const state = mission?.state || 'idle';
  $('mission-phase').textContent = state === 'idle' ? 'Ready when you are' : `${titleCase(state)}${mission.phase ? ` · ${titleCase(mission.phase)}` : ''}`;
  $('mission-phase').parentElement.style.color = ['failed', 'cancelled', 'stopped'].includes(state) ? 'var(--gold)' : 'var(--green)';
  setError('mission-error', mission?.error || latest?.last_error || latest?.flight_error || '');
  refreshEvidence();
  updateControls();
}

function showAgents(value) {
  const entries = Array.isArray(value) ? value : value.agents || [];
  for (const agent of entries) {
    agents.set(agent.id, agent);
    const element = $(`task-${agent.id}`);
    if (!element) continue;
    const tasks = Array.isArray(agent.tasks) ? agent.tasks : [];
    const active = tasks.find(task => !['completed', 'failed', 'cancelled', 'canceled', 'rejected'].includes(
      String(task.status?.state || task.state || '').replace(/^TASK_STATE_/, '').toLowerCase()));
    const state = active?.status?.state || active?.state;
    element.textContent = agent.reachable ? (state ? `A2A task · ${titleCase(state)}` : 'A2A service reachable') : 'A2A service unavailable';
    element.title = agent.url || '';
  }
  $('agent-count').textContent = `${entries.filter(agent => agent.reachable).length} / ${entries.length || 2} reachable`;
}

function showEvents(value) {
  const events = value.events || [];
  if (events.length && !eventTotal) $('event-feed').replaceChildren();
  for (const event of events) {
    if (event.sequence <= lastEventSequence) continue;
    lastEventSequence = Math.max(lastEventSequence, event.sequence || 0);
    eventTotal++;
    recordEvidence(event);
    const row = document.createElement('li');
    row.className = 'event';
    const head = document.createElement('div');
    head.className = 'event-head';
    const route = document.createElement('span');
    route.className = 'event-route';
    route.textContent = event.from && event.to ? `${titleCase(event.from)} → ${titleCase(event.to)}` : titleCase(event.from || event.kind || 'Mission');
    const stamp = document.createElement('time');
    const date = new Date(event.time);
    stamp.textContent = Number.isFinite(date.getTime()) ? date.toLocaleTimeString([], { hour12: false }) : `#${event.sequence}`;
    head.append(route, stamp);
    const message = document.createElement('div');
    message.className = 'event-message';
    message.textContent = event.message || titleCase(event.kind);
    if (event.kind === 'a2a_send' && event.from === 'scout' && event.to === 'inspector' && event.data?.command?.target) {
      const target = event.data.command.target;
      if (Number.isFinite(target.x) && Number.isFinite(target.y)) message.textContent = `Inspect the reported beacon at (${target.x.toFixed(2)}, ${target.y.toFixed(2)}) m. A2A task accepted with Scout's capture evidence.`;
    }
    const kind = document.createElement('div');
    kind.className = 'event-kind';
    kind.textContent = `${event.kind || 'event'}${event.task_id ? ` · ${String(event.task_id).slice(0, 12)}` : ''}`;
    row.append(head, message, kind);
    $('event-feed').prepend(row);
  }
  while ($('event-feed').children.length > 60) $('event-feed').lastElementChild.remove();
  if (Number.isFinite(value.last_sequence)) lastEventSequence = Math.max(lastEventSequence, value.last_sequence);
  $('event-count').textContent = `${eventTotal} received`;
  refreshEvidence();
}

function recordEvidence(event) {
  if (!event.mission_id) return;
  let record = missionEvidence.get(event.mission_id);
  if (!record) {
    record = {};
    missionEvidence.set(event.mission_id, record);
    if (missionEvidence.size > 12) missionEvidence.delete(missionEvidence.keys().next().value);
  }
  if (event.kind === 'sim_result' && event.data?.observation && event.data?.target) {
    if (event.to === 'scout') record.scout = { ...event, observation: event.data.observation, target: event.data.target };
    if (event.to === 'inspector') record.inspection = event;
  }
  if (event.kind === 'a2a_send' && event.from === 'scout' && event.to === 'inspector' && event.data?.command?.evidence && event.data?.command?.target) {
    record.handoff = event;
    // The handed-off observation is also evidence when the initial capture
    // event has already left the server's bounded event history.
    if (!record.scout) record.scout = { ...event, observation: event.data.command.evidence, target: event.data.command.target };
  }
}

function refreshEvidence() {
  const record = missionEvidence.get(mission?.id) || {};
  const reported = record.scout;
  const observation = reported?.observation;
  const target = reported?.target;
  const valid = latest && observation && Number.isFinite(target?.x) && Number.isFinite(target?.y)
    && Number.isFinite(observation.simulation_ns) && observation.epoch === latest.epoch;
  const handoff = valid ? record.handoff : null;
  const inspection = valid && record.inspection?.data?.observation?.epoch === latest.epoch ? record.inspection : null;
  const key = `${mission?.id || ''}/${latest?.epoch}/${valid ? reported.sequence : ''}/${handoff?.sequence || ''}/${inspection?.sequence || ''}/${mission?.state || ''}`;
  if (key === lastEvidenceKey) return;
  lastEvidenceKey = key;
  $('evidence-state').textContent = inspection ? 'Ground verified' : handoff ? 'Shared via A2A' : valid ? 'Air observation' : 'Awaiting observation';
  $('evidence-position').textContent = valid ? `x ${target.x.toFixed(2)} · y ${target.y.toFixed(2)} m` : 'No reported location yet';
  $('evidence-range').textContent = valid && Number.isFinite(observation.range_m) ? `${observation.range_m.toFixed(2)} m` : '—';
  $('evidence-time').textContent = valid ? `${(observation.simulation_ns / 1e9).toFixed(3)} s · epoch ${observation.epoch}` : '—';
  $('evidence-source').textContent = latest?.sensor_mode ? (valid ? 'Scout capture: rendered RGB/depth and estimated camera pose. Timestamped observation shared over A2A.' : 'Waiting for rendered RGB/depth evidence and an estimated camera pose.') : (valid ? 'Scout capture: synthetic beacon camera + measured line of sight. The dashed line marks this captured sightline.' : 'Synthetic beacon camera + line-of-sight ray');
  $('evidence-source').title = valid ? String(observation.sensor || '') : '';
  $('handoff-status').textContent = handoff ? `Scout → Inspector · accepted task ${String(handoff.task_id || '').slice(0, 12)}` : 'No Scout → Inspector handoff yet';
  $('inspection-status').textContent = inspection ? `Go2 verified the beacon at ${(inspection.data.observation.simulation_ns / 1e9).toFixed(3)} s simulation time.` : handoff ? 'Ground inspection is pending.' : 'Waiting for ground verification';
  $('handoff-details').hidden = !handoff;
  $('handoff-payload').textContent = handoff ? JSON.stringify({ task_id: handoff.task_id, ...handoff.data }, null, 2).slice(0, 8000) : '';
  const active = missionActive();
  $('step-survey').className = valid ? 'done' : active ? 'active' : '';
  $('step-handoff').className = handoff ? 'done' : valid && active ? 'active' : '';
  $('step-inspect').className = inspection ? 'done' : handoff && active ? 'active' : '';
  sightline.visible = !!(!latest?.sensor_mode && valid && Array.isArray(observation.origin) && observation.origin.length === 3 && observation.origin.every(Number.isFinite) && description?.target?.position);
  if (sightline.visible) {
    const points = sightlineGeometry.getAttribute('position');
    points.setXYZ(0, ...observation.origin);
    points.setXYZ(1, target.x, target.y, description.target.position[2]);
    points.needsUpdate = true;
    sightline.computeLineDistances();
  }
  renderView();
}

async function action(path, kind) {
  if (actionBusy && kind !== 'stop') return;
  actionBusy = true;
  setError('action-error', '');
  updateControls();
  try {
    await request(path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
    showMission(await request('/api/mission'));
  } catch (error) {
    setError('action-error', `${titleCase(kind)} failed. ${error.message}`);
  } finally {
    actionBusy = false;
    updateControls();
  }
}
$('start').addEventListener('click', () => action('/api/mission/start', 'start'));
$('stop').addEventListener('click', () => action('/api/mission/stop', 'stop'));
$('reset').addEventListener('click', () => action('/api/reset', 'reset'));

async function poll(path, consume, period) {
  const started = performance.now();
  try { consume(await request(typeof path === 'function' ? path() : path)); }
  catch (_) { /* Freshness indicators preserve the last confirmed state. */ }
  setTimeout(() => poll(path, consume, period), Math.max(0, period - (performance.now() - started)));
}

function resize() {
  const { width, height } = host.getBoundingClientRect();
  renderer.setSize(width, height, false);
  camera.aspect = width / Math.max(height, 1);
  camera.updateProjectionMatrix();
  renderView();
}
const projected = new THREE.Vector3();
function updateStatus() {
  const now = performance.now();
  const stale = lastReceived && (now - lastReceived > 2000 || now - lastChanged > 2000);
  $('connection').className = `status ${lastReceived ? (stale ? 'stale' : 'live') : ''}`;
  $('connection').querySelector('span').textContent = lastReceived ? (stale ? 'Updates stale' : 'Live physics') : 'Connecting';
  $('stale-banner').style.display = stale ? 'block' : 'none';
  updateControls();
  updateSensorFreshness();
}
function renderView() {
  for (const label of labels) {
    const position = label.id === 'target' ? description?.target?.position : latest?.robots?.[label.id]?.position;
    if (!position || !latest) { label.element.style.display = 'none'; continue; }
    projected.set(position[0], position[1], position[2] + (label.id === 'target' ? .38 : label.id === 'scout' ? .18 : .32)).project(camera);
    const visible = projected.z < 1 && projected.z > -1 && Math.abs(projected.x) < 1 && Math.abs(projected.y) < 1;
    label.element.style.display = visible ? 'block' : 'none';
    label.element.style.left = `${(projected.x + 1) * host.clientWidth / 2}px`;
    label.element.style.top = `${(1 - projected.y) * host.clientHeight / 2}px`;
  }
  try { renderer.render(world, camera); }
  catch (error) { showViewError(error.message); }
}
// Sensor cards are read-only. Scene meshes remain evaluation truth; these
// images and estimates are the actual acquisition products used by agents.
const cameraCards = new Map();
let toolsLoading = false;
let configuredSensorMode = null;
function numeric(value, digits = 2) { return Number.isFinite(value) ? value.toFixed(digits) : '—'; }
function sensorAge(stamp, epoch) {
  if (!latest || epoch !== latest.epoch || !Number.isFinite(stamp)) return null;
  return latest.time - stamp / 1e9;
}
function sensorFresh(stamp, epoch) {
  const age = sensorAge(stamp, epoch);
  return age !== null && age >= -.1 && age <= .9 && performance.now() - lastReceived <= 2000 && performance.now() - lastChanged <= 2000;
}
function updateSensors() {
  const enabled = latest?.sensor_mode === true;
  $('sensor-card').hidden = !enabled;
  if (configuredSensorMode !== enabled) {
    configuredSensorMode = enabled;
    document.querySelector('.mission-copy').textContent = enabled
      ? 'The drone plans camera coverage from the map, then shares measured target evidence. The Go2 plans its investigation from LiDAR and estimated poses.'
      : 'The drone surveys at 1.4 m and shares its observation. The Go2 investigates while the drone returns and lands.';
    $('mode-footnote').textContent = enabled
      ? '3D overview: simulator truth for evaluation only. Agents use rendered RGB/depth, LiDAR with a static blueprint, and noisy air GNSS/IMU estimates. Beacon detection is geometric/color-based, not a trained vision model. Real local A2A and MAVLink 2 UDP; no physical robot connection.'
      : 'Measured MuJoCo poses. Real local A2A messages. The drone receives MAVLink 2 UDP commands. Legacy detection uses a synthetic downward-facing camera cone and ray visibility. Navigation uses simulator pose, not learned image recognition. No physical robot connection.';
    $('height-label').textContent = enabled ? 'Evaluation air height' : 'Measured air height';
    document.querySelector('.stage-subtitle').textContent = enabled
      ? 'Evaluation truth overview · Agent estimates and camera frames below'
      : 'Crazyflie + Unitree Go2 · One outdoor MuJoCo world';
    lastEvidenceKey = '';
    refreshEvidence();
  }
  if (!enabled) return;
  const sensors = latest.sensors || {};
  $('sensor-stamp').textContent = Number.isFinite(sensors.simulation_ns)
    ? `Acquired ${(sensors.simulation_ns / 1e9).toFixed(3)} s · epoch ${sensors.epoch}` : 'No acquired sensor sample';
  const air = sensors.poses?.scout;
  const ground = sensors.poses?.inspector;
  $('estimated-scout').textContent = air?.position
    ? `Air GNSS/IMU estimate: ${air.position.map(v => numeric(v)).join(', ')} m · ${air.valid ? 'valid measurement' : 'invalid measurement'}`
    : 'Air estimate unavailable';
  $('estimated-inspector').textContent = ground?.pose
    ? `Ground LiDAR estimate: ${numeric(ground.pose[0])}, ${numeric(ground.pose[1])} m · yaw ${numeric(ground.pose[2])} rad · fit quality ${numeric(ground.confidence)} (${ground.trusted ? 'trusted' : 'untrusted'}; not calibrated probability). ${ground.reason || ''}`
    : `Ground estimate unavailable: ${ground?.reason || 'waiting for LiDAR match'}`;
  $('sensor-error').textContent = sensors.error || '';
  if (!cameraCards.size && !toolsLoading) discoverCameras();
  updateSensorFreshness();
}
async function discoverCameras() {
  toolsLoading = true;
  try {
    const tools = await request('/api/tools');
    for (const entry of (tools.cameras || []).slice(0, 4)) {
      if (!['scout', 'inspector'].includes(entry.id) || typeof entry.frame_url !== 'string' || !entry.frame_url.startsWith('/api/cameras/')) continue;
      const figure = document.createElement('figure'); figure.className = 'sensor-camera stale';
      const img = document.createElement('img'); img.alt = `${titleCase(entry.id)} acquired RGB camera frame`; img.hidden = true;
      const caption = document.createElement('figcaption'); caption.textContent = `${titleCase(entry.id)} · waiting for frame`;
      figure.append(img, caption); $('sensor-cameras').append(figure);
      cameraCards.set(entry.id, {id:entry.id, url:entry.frame_url, figure, img, caption, stamp:null, epoch:null, objectURL:null, error:null});
    }
  } catch (error) { $('sensor-error').textContent = `Sensor tools unavailable: ${error.message}`; }
  finally { toolsLoading = false; }
}
async function refreshCameraImages() {
  if (!latest?.sensor_mode) return;
  await Promise.all([...cameraCards.values()].map(async card => {
      if (card.loading || performance.now() < (card.nextRefreshAt || 0)) return;
      card.loading = true;
      card.nextRefreshAt = performance.now() + 500;
      let next = null;
      const previous = card.objectURL;
      try {
        const url = new URL(card.url, location.href);
        url.searchParams.set('display_request', String(Date.now()));
        const response = await fetch(url, {cache:'no-store', signal:AbortSignal.timeout(3000)});
        if (!response.ok) throw new Error(`HTTP ${response.status}`);
        if (!response.headers.get('Content-Type')?.startsWith('image/png')) throw new Error('invalid image content type');
        const stamp = response.headers.get('X-Simulation-NS');
        const epoch = response.headers.get('X-Simulation-Epoch');
        const content = await response.blob();
        if (content.size > 2 * 1024 * 1024) throw new Error('frame exceeds display limit');
        next = URL.createObjectURL(content);
        // Safari may defer image decoding in background tabs. Do not replace
        // or revoke a frame while its decode is still pending, and keep each
        // camera's next fetch behind this complete load/decode transaction.
        const decoded = new Image();
        decoded.alt = card.img.alt;
        decoded.src = next;
        let decodeTimer;
        try {
          await Promise.race([decoded.decode(), new Promise((_, reject) => {
            decodeTimer = setTimeout(() => reject(new Error('image decode timeout')), 2000);
          })]);
        } finally { clearTimeout(decodeTimer); }
        // Install the decoded element itself. Decoding the same URL again on
        // an existing image can wait indefinitely in a background Safari tab.
        card.img.replaceWith(decoded);
        card.img = decoded;
        card.objectURL = next; next = null;
        if (previous) URL.revokeObjectURL(previous);
        card.stamp = stamp !== null && Number.isFinite(Number(stamp)) ? Number(stamp) : null;
        card.epoch = epoch !== null && Number.isFinite(Number(epoch)) ? Number(epoch) : null;
        card.error = null;
      } catch (error) {
        if (previous && next) card.img.src = previous;
        card.error = error.message;
      } finally {
        if (next) URL.revokeObjectURL(next);
        card.loading = false;
        updateSensorFreshness();
      }
  }));
}
function updateSensorFreshness() {
  if (!latest?.sensor_mode) return;
  const sensors = latest.sensors || {};
  const fresh = sensorFresh(sensors.simulation_ns, sensors.epoch);
  $('sensor-status').textContent = !fresh ? 'Stale / unavailable' : sensors.ready ? 'Fresh · ready' : 'Fresh · not trusted';
  for (const card of cameraCards.values()) {
    const good = !card.error && sensorFresh(card.stamp, card.epoch);
    card.figure.classList.toggle('stale', !good);
    const age = sensorAge(card.stamp, card.epoch);
    const stamp = card.stamp === null ? 'no capture stamp' : `${(card.stamp/1e9).toFixed(3)} s · epoch ${card.epoch ?? '?'}`;
    card.caption.textContent = `${titleCase(card.id)} · ${stamp} · ${good ? `${numeric(age, 2)} s old` : 'STALE / unavailable'}${card.error ? ` · ${card.error}` : ''}`;
  }
}

// Render on actual updates. Some native browser hosts suppress animation-frame
// callbacks while their window is observed externally, despite delivering
// fetch/timer updates. Event-driven draws also avoid repeating unchanged poses.
controls.addEventListener('change', renderView);
new ResizeObserver(resize).observe(host);
resize();
setInterval(updateStatus, 250);
poll('/api/mission', showMission, 500);
poll('/api/agents', showAgents, 1000);
poll(() => `/api/events?after=${lastEventSequence}`, showEvents, 500);
try {
  loadScene(await request('/api/scene'));
  poll('/api/state', applyState, 1000 / 32);
} catch (error) {
  $('load-message').textContent = `Unable to load the physics scene. ${error.message}`;
}
