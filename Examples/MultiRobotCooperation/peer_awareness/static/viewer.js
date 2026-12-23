import * as THREE from 'three';
import { OrbitControls } from 'three/addons/controls/OrbitControls.js';

const $ = id => document.getElementById(id);
const host = $('viewport');
const scene = new THREE.Scene();
scene.background = new THREE.Color('#111b26');
THREE.Object3D.DEFAULT_UP.set(0, 0, 1);
const camera = new THREE.PerspectiveCamera(42, 1, .05, 100);
camera.up.set(0, 0, 1); camera.position.set(8, -10, 9);
const renderer = new THREE.WebGLRenderer({ antialias: true });
renderer.setPixelRatio(Math.min(window.devicePixelRatio || 1, 2));
renderer.outputColorSpace = THREE.SRGBColorSpace;
host.append(renderer.domElement);
const controls = new OrbitControls(camera, renderer.domElement);
controls.target.set(0, 0, .1); controls.update();
scene.add(new THREE.HemisphereLight('#d4e8ff', '#394047', 2.4));
const light = new THREE.DirectionalLight('#fff4df', 3);
light.position.set(-3, -4, 9); scene.add(light);
const bodies = new Map(), meshes = new Map(), estimates = new Map();
const line = new THREE.Line(new THREE.BufferGeometry(), new THREE.LineBasicMaterial({ color: '#91dfba' }));
line.visible = false; scene.add(line);
let lastReceived = 0, lastState = null, busy = false;
const fragment = new URLSearchParams(location.hash.slice(1));
if (fragment.has('token')) { $('token').value = fragment.get('token'); history.replaceState(null, '', location.pathname); }

async function request(path, options = {}) {
  const response = await fetch(path, { cache: 'no-store', signal: AbortSignal.timeout(3500), ...options });
  const value = await response.json();
  if (!response.ok) throw new Error(value.error || `HTTP ${response.status}`);
  return value;
}
function geometry(surface) {
  const s = surface.size;
  if (surface.type === 'mesh') return meshes.get(surface.mesh);
  if (surface.type === 'plane') return new THREE.PlaneGeometry(2*(s[0] || 5), 2*(s[1] || 4));
  if (surface.type === 'box') return new THREE.BoxGeometry(2*s[0], 2*s[1], 2*s[2]);
  if (surface.type === 'sphere') return new THREE.SphereGeometry(s[0], 20, 12);
  if (surface.type === 'ellipsoid') return new THREE.SphereGeometry(1, 20, 12).scale(...s);
  if (surface.type === 'cylinder') return new THREE.CylinderGeometry(s[0], s[0], 2*s[1], 20).rotateX(Math.PI/2);
  if (surface.type === 'capsule') return new THREE.CapsuleGeometry(s[0], 2*s[1], 8, 12).rotateX(Math.PI/2);
  throw new Error(`Unknown scene geometry ${surface.type}`);
}
function loadScene(value) {
  for (const mesh of value.meshes) {
    const shape = new THREE.BufferGeometry();
    shape.setAttribute('position', new THREE.Float32BufferAttribute(mesh.positions, 3));
    shape.setIndex(mesh.indices); shape.computeVertexNormals(); meshes.set(mesh.id, shape);
  }
  for (const body of value.bodies) { const group = new THREE.Group(); bodies.set(body.id, group); scene.add(group); }
  for (const surface of value.geoms) {
    const color = surface.rgba;
    const shape = new THREE.Mesh(geometry(surface), new THREE.MeshStandardMaterial({
      color: new THREE.Color(...color.slice(0, 3)), opacity: color[3], transparent: color[3] < 1, roughness: .7,
    }));
    shape.position.fromArray(surface.position); shape.quaternion.fromArray(surface.quaternion);
    bodies.get(surface.body).add(shape);
  }
  for (const [name, color] of [['scout', '#66ccff'], ['inspector', '#f0bc70']]) {
    const ring = new THREE.Mesh(new THREE.RingGeometry(.42, .45, 50),
      new THREE.MeshBasicMaterial({ color, side: THREE.DoubleSide }));
    ring.visible = false; estimates.set(name, ring); scene.add(ring);
    const card = document.createElement('div'); card.className = 'card';
    const title = document.createElement('strong'); title.textContent = name;
    const detail = document.createElement('pre'); detail.id = `robot-${name}`;
    card.append(title, detail); $('robots').append(card);
  }
  $('loading').hidden = true;
}
function apply(state) {
  if (state.body_positions.length !== bodies.size*3 || state.body_quaternions_xyzw.length !== bodies.size*4) throw new Error('Invalid body snapshot');
  for (const [id, body] of bodies) { body.position.fromArray(state.body_positions, id*3); body.quaternion.fromArray(state.body_quaternions_xyzw, id*4); }
  $('clock').textContent = `${state.time.toFixed(1)} s · epoch ${state.epoch}`;
  $('status').textContent = state.armed ? 'Started' : 'Stopped';
  for (const [name, ring] of estimates) {
    const pose = state.sensors.poses[name];
    const age = pose ? state.time-pose.simulation_ns/1e9 : Infinity;
    const fresh = pose?.trusted && age >= 0 && age <= .9 && state.sensors.ready;
    ring.visible = !!pose?.trusted;
    ring.material.opacity = fresh ? 1 : .25; ring.material.transparent = !fresh;
    if (pose?.trusted) ring.position.set(pose.pose[0], pose.pose[1], .015);
    $(`robot-${name}`).textContent = pose?.trusted
      ? `LiDAR: (${pose.pose[0].toFixed(2)}, ${pose.pose[1].toFixed(2)}) m\nCapture age: ${age.toFixed(2)} s · ${fresh ? 'fresh' : 'stale'}\nFit quality: ${(pose.confidence*100).toFixed(0)}% (uncalibrated)`
      : `Localization unavailable\n${pose?.reason || 'Acquiring LiDAR'}`;
  }
  $('peers').replaceChildren(); line.visible = false;
  for (const entry of state.peers) {
    const block = document.createElement('p'); block.className = entry.fresh ? 'fresh' : 'stale';
    const source = entry.pair.requester.source;
    const observation = entry.pair.requester.observation;
    block.textContent = `${entry.requester} → ${entry.helper}: ${entry.fresh ? 'fresh' : entry.reason}\nSource: …${source.device.slice(-12)} · ${source.service}\nCapture age: ${(state.time-observation.simulation_ns/1e9).toFixed(2)} s`;
    block.title = `${source.device}/${source.app}/${source.service}/${source.stream}`;
    block.style.whiteSpace = 'pre-wrap'; $('peers').append(block);
    const a = entry.pair.requester.observation.position_m;
    const b = entry.pair.helper.observation.position_m;
    line.geometry.dispose(); line.geometry = new THREE.BufferGeometry().setFromPoints([
      new THREE.Vector3(a[0], a[1], .12), new THREE.Vector3(b[0], b[1], .12),
    ]); line.material.color.set(entry.fresh ? '#91dfba' : '#dc786d'); line.visible = true;
  }
  if (!state.peers.length) $('peers').textContent = 'Waiting for authenticated bridge.';
  const task = state.tasks.at(-1);
  $('task').textContent = task ? `${task.robot} → ${task.peer}\n${task.state}: ${task.phase}\n${task.distance_m === undefined ? '' : `Distance ${task.distance_m.toFixed(2)} m\n`}Travel ${task.traveled_m.toFixed(2)} / ${task.max_travel_m.toFixed(1)} m\n${task.error || task.hold_reason || task.result?.reason || ''}` : 'No task.';
  if (state.last_error) $('error').textContent = state.last_error;
  // Safari can suspend animation frames in a background operator window.
  // Paint every received snapshot too, so telemetry and the scene agree.
  renderer.render(scene, camera);
}
async function poll() {
  try { const state = await request('/api/state'); apply(state); lastState = state; lastReceived = performance.now(); }
  catch (error) { $('error').textContent = error.message; }
  setTimeout(poll, 120);
}
for (const action of ['start', 'stop', 'reset']) $(''+action).addEventListener('click', async () => {
  if (busy) return;
  busy = true; $('error').textContent = '';
  try { await request(`/api/${action}`, { method: 'POST', headers: { Authorization: `Bearer ${$('token').value}`, 'Content-Type': 'application/json' }, body: '{}' }); }
  catch (error) { $('error').textContent = error.message; }
  finally { busy = false; }
});
function resize() {
  camera.aspect = host.clientWidth/host.clientHeight; camera.updateProjectionMatrix();
  renderer.setSize(host.clientWidth, host.clientHeight); renderer.render(scene, camera);
}
new ResizeObserver(resize).observe(host);
resize();
function render() {
  const stale = lastReceived && performance.now()-lastReceived > 1500;
  if (stale) { $('status').textContent = 'Connection stale'; line.material.color.set('#dc786d'); for (const ring of estimates.values()) { ring.material.opacity = .2; ring.material.transparent = true; } }
  renderer.render(scene, camera); requestAnimationFrame(render);
}
try { loadScene(await request('/api/scene')); render(); poll(); }
catch (error) { $('loading').textContent = error.message; }
