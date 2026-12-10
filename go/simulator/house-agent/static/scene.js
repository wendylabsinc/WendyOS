import * as THREE from './vendor/three.module.js';
import { OrbitControls } from './vendor/OrbitControls.js';

// Render the simulator's XY floor in Three's XZ plane. Heights are visual only;
// robot positions, routes, cup ownership and appliance states come from /api/state.
const point = (x, y, height = 0) => new THREE.Vector3(x, height, -y);
const robotColors = { helper: 0x32765f, vacuum: 0xc48145 };
const furniture = new Set(['sofa', 'coffee_table', 'kitchen_counter', 'bed']);

export function createHouseView(canvas, labelRoot, message) {
  const renderer = new THREE.WebGLRenderer({ canvas, antialias: true, alpha: false });
  renderer.setPixelRatio(Math.min(window.devicePixelRatio || 1, 2));
  renderer.shadowMap.enabled = true;
  renderer.shadowMap.type = THREE.PCFSoftShadowMap;
  renderer.setClearColor(0xe8e9df);
  const scene = new THREE.Scene();
  const camera = new THREE.PerspectiveCamera(40, 1, .1, 100);
  const controls = new OrbitControls(camera, canvas);
  controls.enableDamping = true;
  controls.dampingFactor = .12;
  controls.minDistance = 4;
  controls.maxDistance = 38;
  controls.maxPolarAngle = Math.PI / 2 - .08;
  controls.screenSpacePanning = false;
  scene.add(new THREE.HemisphereLight(0xfffaf0, 0x77836d, 2.4));
  const sun = new THREE.DirectionalLight(0xfff3db, 3.2);
  sun.position.set(-5, 12, 8);
  sun.castShadow = true;
  sun.shadow.mapSize.set(1024, 1024);
  Object.assign(sun.shadow.camera, { left: -9, right: 9, top: 8, bottom: -8, near: .5, far: 35 });
  sun.shadow.normalBias = .035;
  scene.add(sun);
  const roomLight = new THREE.PointLight(0xffd991, 0, 8, 2);
  roomLight.position.copy(point(-3, 1, 2.2));
  scene.add(roomLight);
  let world, state, previous, receivedAt = 0, interval = 500, lastFrame = 0;
  let walls = [], robots = new Map(), dirt = new Map(), labels = [], routes = [], cameraEstimates = new Map();
  let cup, acIndicator, dishwasherIndicator, lamp, cutaway = true;
  let siteData = null, siteMode = true;
  const showingSite = () => siteMode && siteData !== null;

  function material(color) {
    return new THREE.MeshStandardMaterial({ color, roughness: .8 });
  }
  function mesh(parent, geometry, color, position) {
    const object = new THREE.Mesh(geometry, material(color));
    object.position.copy(position);
    object.castShadow = true;
    object.receiveShadow = true;
    parent.add(object);
    return object;
  }
  function box(parent, x, y, z, width, depth, height, color) {
    return mesh(parent, new THREE.BoxGeometry(width, height, depth), color, point(x, y, z));
  }
  function cylinder(parent, x, y, z, radius, height, color) {
    return mesh(parent, new THREE.CylinderGeometry(radius, radius, height, 24), color, point(x, y, z));
  }
  function label(text, position, kind = '') {
    const element = document.createElement('span');
    element.className = 'scene-label ' + kind;
    element.textContent = text;
    labelRoot.append(element);
    const item = { element, position };
    labels.push(item);
    return item;
  }
  function dispose(object) {
    object.traverse(child => {
      child.geometry?.dispose();
      if (Array.isArray(child.material)) child.material.forEach(value => value.dispose());
      else child.material?.dispose();
    });
    object.removeFromParent();
  }
  function build(next) {
    if (world) dispose(world);
    world = new THREE.Group();
    scene.add(world);
    walls = []; robots = new Map(); dirt = new Map(); labels = []; routes = []; cameraEstimates = new Map();
    labelRoot.replaceChildren();
    if (showingSite()) {
      roomLight.intensity = 0;
      const palette = {Floor:0xd4cab0,Wall:0xb8bfb8,Sofa:0x66856e,Chair:0x8f6b4d,Table:0x946e4a,
        Storage:0xa89470,Television:0x202629,Refrigerator:0xccd4cc,Sink:0x99aeb0};
      const named = new Set();
      for (const item of siteData.preview.meshes) {
        const geometry = new THREE.BufferGeometry();
        const vertices = item.vertices.flatMap(([x,y,z]) => [x, z-siteData.floor_z, -y]);
        geometry.setAttribute('position', new THREE.Float32BufferAttribute(vertices, 3));
        geometry.setIndex(item.triangles.flat()); geometry.computeVertexNormals();
        const object = mesh(world, geometry, palette[item.category] || 0xa3a89c, new THREE.Vector3());
        object.material.side = THREE.DoubleSide;
        const structural = item.category.startsWith('Wall') || item.category.startsWith('Door') || item.category === 'Window';
        if (structural) walls.push({name:'scan-wall', wall:object});
        else if (item.category !== 'Floor' && item.category !== 'Chair' && !named.has(item.category)) {
          const bounds = new THREE.Box3().setFromObject(object), center = bounds.getCenter(new THREE.Vector3());
          center.y = bounds.max.y + .15;
          label(item.category, center, 'room-label'); named.add(item.category);
        }
      }
      return;
    }
    box(world, 0, 0, -.2, 12.35, 8.35, .35, 0xc5c8b7);
    box(world, 0, 0, -.035, 12, 8, .08, 0xede8d9);
    for (const [id, room] of Object.entries(next.rooms)) {
      const [x0, y0, x1, y1] = room.bounds;
      const color = id === 'living_room' ? 0xdfd5bd : id === 'kitchen' ? 0xd5ddd0 : 0xe6dbca;
      box(world, (x0 + x1) / 2, (y0 + y1) / 2, .012, x1 - x0, y1 - y0, .025, color);
      // Procedural floor seams need no textures or external assets.
      for (let x = x0 + .6; x < x1; x += .6) box(world, x, (y0 + y1) / 2, .027, .012, y1 - y0, .003, 0xc7c8b6);
      if (id === 'kitchen') for (let y = y0 + .6; y < y1; y += .6) box(world, (x0 + x1) / 2, y, .027, x1 - x0, .012, .003, 0xc7c8b6);
      label(room.label, point(x0 + (x1 - x0) * .5, y1 - .38, .08), 'room-label');
      const particles = [];
      for (let i = 0; i < 16; i++) {
        const [x, y] = room.target;
        const particle = mesh(world, new THREE.DodecahedronGeometry(.035 + (i % 3) * .009), 0x9d8760,
          point(x + Math.sin(i * 17) * .65, y + Math.cos(i * 13) * .5, .06));
        particles.push(particle);
      }
      dirt.set(id, particles);
    }
    for (const [name, x, y, sx, sy] of next.obstacles) {
      if (!furniture.has(name)) {
        const wall = box(world, x, y, .8, sx * 2, sy * 2, 1.6, 0xe5e5d8);
        walls.push({ name, wall });
      } else if (name === 'sofa') {
        box(world, x, y, .23, sx * 2, sy * 2, .34, 0x6e8068);
        box(world, x - sx + .1, y, .5, .2, sy * 2, .4, 0x71866c);
        for (const end of [-1, 1]) box(world, x, y + end * (sy - .1), .5, sx * 2, .2, .4, 0x71866c);
        for (const seat of [-.78, 0, .78]) box(world, x + .08, y + seat, .44, .85, .72, .12, 0x96a389);
      } else if (name === 'coffee_table') {
        box(world, x, y, .64, sx * 2, sy * 2, .12, 0xad875f);
        for (const dx of [-1, 1]) for (const dy of [-1, 1]) box(world, x + dx * (sx - .12), y + dy * (sy - .12), .3, .09, .09, .6, 0x7d694f);
      } else if (name === 'bed') {
        box(world, x, y, .22, sx * 2, sy * 2, .35, 0xb69b77);
        box(world, x, y, .48, sx * 2 - .08, sy * 2 - .08, .22, 0xf3eee1);
        box(world, x, y - .3, .61, sx * 2 - .06, sy * 1.35, .08, 0x9aa99c);
        for (const dx of [-.38, .38]) box(world, x + dx, y + .65, .64, .62, .42, .12, 0xfffcf1);
      } else {
        box(world, x, y, .33, sx * 2, sy * 2, .66, 0x869987);
        box(world, x, y, .68, sx * 2, sy * 2, .04, 0xf2eee3);
        box(world, x + .48, y, .705, .6, .6, .015, 0x33403b);
        for (const dx of [.34, .63]) for (const dy of [-.15, .15]) cylinder(world, x + dx, y + dy, .718, .09, .01, 0x65736c);
        box(world, x - .5, y, .705, .58, .48, .016, 0x809491);
        box(world, x - .5, y + sy + .015, .35, .65, .03, .56, 0xd6ded6);
        dishwasherIndicator = box(world, x - .5, y + sy + .035, .56, .28, .02, .04, 0x758578);
      }
    }
    box(world, -5.82, 0, 1.25, .28, 1.1, .38, 0xf8f8ee);
    acIndicator = box(world, -5.665, 0, 1.16, .025, .9, .06, 0x77867b);
    lamp = cylinder(world, -3, 1, 2.1, .22, .08, 0xe9e3cb);
    lamp.castShadow = false;
    for (const robot of next.robots) {
      const group = new THREE.Group();
      world.add(group);
      const radius = robot.id === 'helper' ? .28 : .22;
      cylinder(group, 0, 0, .23, radius, .36, robotColors[robot.id] || 0x607a79);
      cylinder(group, 0, 0, .39, radius * .9, .035, 0xe6ebdf);
      box(group, 0, 0, .45, .24, .24, .12, 0x344c44);
      const badge = label(robot.id === 'helper' ? 'Helper' : 'Vacuum', new THREE.Vector3(), 'robot-label ' + robot.id);
      robots.set(robot.id, { group, badge });
    }
    cup = new THREE.Group();
    world.add(cup);
    cylinder(cup, 0, 0, .13, .11, .23, 0xd6a842);
    cylinder(cup, 0, 0, .248, .085, .005, 0x695334);
    const handle = mesh(cup, new THREE.TorusGeometry(.065, .018, 8, 16), 0xd6a842, point(.13, 0, .14));
    handle.rotation.y = Math.PI / 2;
    cup.userData.badge = label('Cup', new THREE.Vector3(), 'cup-label');
  }

  function resize() {
    const width = Math.max(1, canvas.clientWidth), height = Math.max(1, canvas.clientHeight);
    renderer.setSize(width, height, false);
    camera.aspect = width / height;
    camera.updateProjectionMatrix();
  }
  function home(top = false) {
    const halfFov = Math.atan(Math.tan(THREE.MathUtils.degToRad(camera.fov / 2)) * Math.min(camera.aspect, 1));
    const bounds = showingSite() ? siteData.preview.bounds : null;
    const radius = bounds ? Math.hypot(bounds[1][0]-bounds[0][0],bounds[1][1]-bounds[0][1])/2 : 7.5;
    const distance = Math.min(37, radius / Math.sin(halfFov));
    controls.target.copy(bounds ? point((bounds[0][0]+bounds[1][0])/2,(bounds[0][1]+bounds[1][1])/2,.3) : point(0,0,.15));
    camera.position.copy(new THREE.Vector3(...(top ? [0, 1, .001] : [9, 12, 14])).normalize().multiplyScalar(distance)).add(controls.target);
    controls.update();
  }
  const observer = new ResizeObserver(resize);
  observer.observe(canvas);
  resize(); home();
  document.getElementById('camera-home').onclick = () => home();
  document.getElementById('camera-top').onclick = () => home(true);
  document.getElementById('camera-walls').onclick = event => {
    cutaway = !cutaway;
    event.currentTarget.setAttribute('aria-pressed', String(cutaway));
    render(performance.now(), true);
  };
  canvas.addEventListener('keydown', event => {
    if (!['ArrowLeft', 'ArrowRight', 'ArrowUp', 'ArrowDown', '+', '=', '-', 'Home'].includes(event.key)) return;
    event.preventDefault();
    if (event.key === 'Home') { home(); return; }
    const offset = camera.position.clone().sub(controls.target);
    const spherical = new THREE.Spherical().setFromVector3(offset);
    if (event.key === 'ArrowLeft') spherical.theta -= .12;
    if (event.key === 'ArrowRight') spherical.theta += .12;
    if (event.key === 'ArrowUp') spherical.phi -= .1;
    if (event.key === 'ArrowDown') spherical.phi += .1;
    if (event.key === '+' || event.key === '=') spherical.radius *= .9;
    if (event.key === '-') spherical.radius *= 1.1;
    spherical.phi = THREE.MathUtils.clamp(spherical.phi, .001, controls.maxPolarAngle);
    spherical.radius = THREE.MathUtils.clamp(spherical.radius, controls.minDistance, controls.maxDistance);
    camera.position.copy(controls.target).add(new THREE.Vector3().setFromSpherical(spherical));
    controls.update();
  });
  canvas.addEventListener('webglcontextlost', event => {
    event.preventDefault(); message.hidden = false;
    message.textContent = '3D graphics paused. Reload the page to restore the view.';
  });
  canvas.addEventListener('webglcontextrestored', () => { message.hidden = true; });

  function update(next) {
    const now = performance.now();
    const sameRun = state?.run_id === next.run_id && state?.epoch === next.epoch;
    previous = sameRun ? state : null;
    interval = sameRun ? Math.max(100, Math.min(1500, now - receivedAt)) : 500;
    receivedAt = now;
    if (!sameRun) build(next);
    state = next;
    message.hidden = true;
    for (const visual of cameraEstimates.values()) { visual.group.visible = false; visual.badge.element.hidden = true; }
    for (const estimate of next.vision?.cameras || []) {
      const candidate = estimate.origin === 'live' && document.getElementById('show-candidate').checked && estimate.status === 'uncertain';
      const pose = candidate ? estimate.candidate_pose : estimate.status === 'estimated' ? estimate.pose : null;
      if (!pose || pose.length !== 3 || !pose.every(Number.isFinite) || Date.now()/1000-estimate.captured_at > 5) continue;
      const frame = showingSite() ? siteData.preview.coordinate_frame : 'house-map';
      if (estimate.frame !== frame) continue;
      let visual = cameraEstimates.get(estimate.id);
      if (!visual) {
        const group = new THREE.Group(); world.add(group);
        const marker = box(group, 0, 0, 0, .22, .16, .14, 0x4c83a5);
        const arrow = new THREE.ArrowHelper(new THREE.Vector3(1,0,0), new THREE.Vector3(), .9, 0x4c83a5, .2, .12);
        group.add(arrow);
        visual = {group, arrow, marker, badge: label(estimate.id.replace('_camera', '').replaceAll('_',' ')+' · estimate', new THREE.Vector3(), 'camera-label')};
        cameraEstimates.set(estimate.id, visual);
      }
      const [x,y,yaw] = pose;
      const color = candidate ? 0xc48145 : 0x4c83a5;
      visual.marker.material.color.setHex(color); visual.arrow.setColor(color);
      visual.badge.element.textContent = estimate.id.replaceAll('_',' ') + (candidate ? ' · UNCONFIRMED' : ' · estimate');
      visual.group.visible = true; visual.badge.element.hidden = false;
      visual.capturedAt = estimate.captured_at;
      visual.group.position.copy(point(x,y,estimate.height_m));
      visual.arrow.setDirection(new THREE.Vector3(Math.cos(yaw),0,-Math.sin(yaw)));
      visual.badge.position.copy(point(x,y,estimate.height_m+.25));
    }
    if (showingSite()) { render(now, true); return; }
    for (const [room, particles] of dirt) particles.forEach((particle, i) => { particle.visible = i < Math.ceil((state.dirt[room] || 0) * particles.length); });
    const cooling = state.appliances.air_conditioner.on;
    acIndicator.material.color.setHex(cooling ? 0x53b9d1 : 0x77867b);
    acIndicator.material.emissive.setHex(cooling ? 0x154552 : 0);
    dishwasherIndicator.material.color.setHex(state.appliances.dishwasher.on ? 0x63b990 : 0x758578);
    const light = state.appliances.living_room_light;
    roomLight.intensity = light.on ? light.brightness * 8 : 0;
    lamp.material.emissive.setHex(light.on ? 0xffc66b : 0);
    lamp.material.emissiveIntensity = light.brightness;
    routes.forEach(dispose); routes = [];
    for (const task of state.tasks || []) {
      if (task.state !== 'running' || task.command?.generation !== state.generation || !task.path?.length) continue;
      const robot = state.robots.find(value => value.id === task.robot);
      if (!robot) continue;
      const points = [robot.position, ...task.path].map(([x, y]) => point(x, y, .045));
      const route = new THREE.Line(new THREE.BufferGeometry().setFromPoints(points),
        new THREE.LineDashedMaterial({ color: robotColors[task.robot] || 0x607a79, dashSize: .12, gapSize: .08 }));
      route.computeLineDistances(); world.add(route); routes.push(route);
    }
    // Paint snapshots immediately, including when a browser suspends animation frames.
    render(now, true);
  }
  const projected = new THREE.Vector3();
  let updatingControls = false;
  controls.addEventListener('change', () => {
    if (!updatingControls) render(performance.now(), true);
  });
  function render(now, once = false) {
    if (!once) requestAnimationFrame(render);
    if (renderer.getContext().isContextLost() || (!once && (document.hidden || now - lastFrame < 1000 / 30))) return;
    lastFrame = now;
    if (!once) {
      updatingControls = true;
      controls.update();
      updatingControls = false;
    }
    // Keep front exterior walls and interior partitions low in cutaway mode.
    for (const { name, wall } of walls) {
      if (name === 'scan-wall') { wall.visible = !cutaway; continue; }
      const front = (name === 'east' && camera.position.x > 0) || (name === 'west' && camera.position.x < 0)
        || (name === 'south' && camera.position.z > 0) || (name === 'north' && camera.position.z < 0);
      const height = cutaway ? (front ? .18 : name.includes('partition') ? .5 : 1.6) : 1.6;
      wall.scale.y = height / 1.6; wall.position.y = height / 2;
    }
    if (state) {
      for (const visual of cameraEstimates.values()) {
        if (Date.now()/1000 - visual.capturedAt > 5) { visual.group.visible = false; visual.badge.element.hidden = true; }
      }
      if (!showingSite()) {
      const alpha = Math.min(1, (now - receivedAt) / interval);
      for (const robot of state.robots) {
        const old = previous?.robots.find(value => value.id === robot.id);
        const [x, y] = robot.position.map((value, i) => old ? old.position[i] + (value - old.position[i]) * alpha : value);
        const visual = robots.get(robot.id);
        visual.group.position.copy(point(x, y));
        visual.badge.position.copy(point(x, y, .85));
      }
      const carrier = robots.get(state.cup.held_by);
      const resting = state.landmarks[state.cup.location];
      cup.visible = Boolean(carrier || resting);
      if (carrier) cup.position.copy(carrier.group.position).add(new THREE.Vector3(.13, .52, 0));
      else if (resting) cup.position.copy(point(...resting));
      cup.userData.badge.position.copy(cup.position).add(new THREE.Vector3(0, .55, 0));
      cup.userData.badge.element.hidden = !cup.visible || Boolean(carrier);
      }
    }
    renderer.render(scene, camera);
    for (const item of labels) {
      projected.copy(item.position).project(camera);
      const visible = projected.z > -1 && projected.z < 1 && Math.abs(projected.x) < .98 && Math.abs(projected.y) < .98;
      item.element.style.visibility = visible ? 'visible' : 'hidden';
      item.element.style.transform = `translate(${(projected.x + 1) * canvas.clientWidth / 2}px, ${(1 - projected.y) * canvas.clientHeight / 2}px) translate(-50%, -100%)`;
    }
  }
  requestAnimationFrame(render);
  function setSite(value) {
    siteData = value;
    if (state) { build(state); update(state); home(); }
  }
  function setSiteMode(value) {
    if (siteMode === value) return;
    siteMode = value;
    if (state) { build(state); update(state); home(); }
  }
  return { update, setSite, setSiteMode };
}
