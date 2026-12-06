import * as THREE from 'three';
import { OrbitControls } from 'three/addons/controls/OrbitControls.js';

// This view only displays received MuJoCo body poses. Selecting or moving the
// camera never supplies a navigation target or substitutes a localization pose.
export class PlaygroundViewer {
  constructor(canvas, status, labelHost, onSelect) {
    this.canvas = canvas;
    this.status = status;
    this.labelHost = labelHost;
    this.onSelect = onSelect;
    this.bodies = new Map();
    this.robotBodies = new Map();
    this.markers = new Map();
    this.labels = new Map();
    this.selection = new Set();
    this.robotState = {};
    this.revision = null;
    this.raycaster = new THREE.Raycaster();
    this.pointer = new THREE.Vector2();
    this.projected = new THREE.Vector3();
    this.scene = new THREE.Scene();
    this.scene.background = new THREE.Color('#101b25');
    this.scene.fog = new THREE.Fog('#101b25', 20, 46);
    this.camera = new THREE.PerspectiveCamera(42, 1, .04, 90);
    this.camera.up.set(0, 0, 1);
    const context = canvas.getContext('webgl2', { antialias: true }) || canvas.getContext('webgl2', { antialias: false });
    if (!context) throw Error('This browser could not create a WebGL 2 view. Robot controls remain available.');
    this.renderer = new THREE.WebGLRenderer({ canvas, context });
    this.renderer.setPixelRatio(Math.min(devicePixelRatio || 1, 2));
    this.renderer.outputColorSpace = THREE.SRGBColorSpace;
    this.renderer.toneMapping = THREE.ACESFilmicToneMapping;
    this.renderer.toneMappingExposure = 1.15;
    this.renderer.shadowMap.enabled = true;
    this.renderer.shadowMap.type = THREE.PCFSoftShadowMap;
    this.controls = new OrbitControls(this.camera, canvas);
    this.controls.enableDamping = true;
    this.controls.dampingFactor = .09;
    this.controls.minDistance = 1;
    this.controls.maxDistance = 25;
    this.controls.maxPolarAngle = Math.PI / 2.02;
    this.controls.screenSpacePanning = false;
    this.scene.add(new THREE.HemisphereLight('#d8efff', '#4b5a59', 2.2));
    const sun = new THREE.DirectionalLight('#fff0d6', 3.2);
    sun.position.set(-4, -5, 11);
    sun.castShadow = true;
    sun.shadow.mapSize.set(2048, 2048);
    Object.assign(sun.shadow.camera, { left: -9, right: 9, top: 8, bottom: -8, near: .5, far: 30 });
    sun.shadow.normalBias = .012;
    this.scene.add(sun);
    this.world = new THREE.Group();
    this.scene.add(this.world);
    const grid = new THREE.GridHelper(16, 32, '#3a5b6d', '#2a4659');
    grid.rotation.x = Math.PI / 2;
    grid.position.z = .004;
    grid.material.transparent = true;
    grid.material.opacity = .35;
    this.scene.add(grid);
    this.overview();
    this.resizeObserver = new ResizeObserver(() => this.resize());
    this.resizeObserver.observe(canvas.parentElement);
    canvas.addEventListener('pointerdown', event => { this.down = { x: event.clientX, y: event.clientY, button: event.button }; });
    canvas.addEventListener('pointerup', event => {
      if (!this.down || this.down.button !== 0 || Math.hypot(event.clientX - this.down.x, event.clientY - this.down.y) > 5) return;
      const bounds = canvas.getBoundingClientRect();
      this.pointer.set((event.clientX - bounds.left) / bounds.width * 2 - 1, 1 - (event.clientY - bounds.top) / bounds.height * 2);
      this.raycaster.setFromCamera(this.pointer, this.camera);
      const hit = this.raycaster.intersectObject(this.world, true).find(value => value.object.userData.robotID);
      onSelect(hit?.object.userData.robotID || null, event.shiftKey || event.metaKey || event.ctrlKey);
      this.down = null;
    });
    this.resize();
    this.renderer.setAnimationLoop(() => { this.controls.update(); this.paint(); });
  }

  overview() {
    this.camera.position.set(8.7, -11.2, 9.5);
    this.controls.target.set(0, 0, .35);
    this.controls.update();
    this.paint();
  }

  focus(ids) {
    const positions = [...ids].map(id => this.bodies.get(this.robotBodies.get(id))?.position).filter(Boolean);
    if (!positions.length) return;
    const box = new THREE.Box3().setFromPoints(positions);
    const center = box.getCenter(new THREE.Vector3());
    const distance = Math.max(3, box.getSize(new THREE.Vector3()).length() * 1.5);
    this.controls.target.copy(center);
    this.camera.position.copy(center).add(new THREE.Vector3(.7, -1, .8).normalize().multiplyScalar(distance));
    this.controls.update();
    this.paint();
  }

  clearWorld() {
    const geometries = new Set(), materials = new Set();
    this.world.traverse(item => { if (item.geometry) geometries.add(item.geometry); if (item.material) materials.add(item.material); });
    for (const shape of geometries) shape.dispose();
    for (const material of materials) material.dispose();
    this.world.clear();
    this.bodies.clear();
    this.robotBodies.clear();
    this.markers.clear();
    this.labels.clear();
    this.labelHost.replaceChildren();
  }

  loadScene(value) {
    if (!value || !Array.isArray(value.bodies) || !Array.isArray(value.meshes) || !Array.isArray(value.geoms)) throw Error('Invalid scene description.');
    this.clearWorld();
    const meshes = new Map();
    for (const mesh of value.meshes) {
      const shape = new THREE.BufferGeometry();
      shape.setAttribute('position', new THREE.Float32BufferAttribute(mesh.positions, 3));
      shape.setIndex(mesh.indices);
      shape.computeVertexNormals();
      meshes.set(mesh.id, shape);
    }
    for (const body of value.bodies) {
      const group = new THREE.Group();
      group.name = body.name;
      this.bodies.set(body.id, group);
      this.world.add(group);
    }
    for (const [id, body] of Object.entries(value.robot_bodies || {})) this.robotBodies.set(id, body);
    const geometry = surface => {
      const s = surface.size;
      if (surface.type === 'mesh') return meshes.get(surface.mesh);
      if (surface.type === 'plane') return new THREE.PlaneGeometry(2 * (s[0] || 8), 2 * (s[1] || 8));
      if (surface.type === 'box') return new THREE.BoxGeometry(2 * s[0], 2 * s[1], 2 * s[2]);
      if (surface.type === 'sphere') return new THREE.SphereGeometry(s[0], 20, 12);
      if (surface.type === 'ellipsoid') return new THREE.SphereGeometry(1, 20, 12).scale(...s);
      if (surface.type === 'cylinder') return new THREE.CylinderGeometry(s[0], s[0], 2 * s[1], 20).rotateX(Math.PI / 2);
      if (surface.type === 'capsule') return new THREE.CapsuleGeometry(s[0], 2 * s[1], 8, 12).rotateX(Math.PI / 2);
      throw Error(`Unsupported scene surface: ${surface.type}`);
    };
    for (const surface of value.geoms) {
      const rgba = surface.rgba;
      const material = new THREE.MeshStandardMaterial({ color: new THREE.Color(...rgba.slice(0, 3)), opacity: rgba[3], transparent: rgba[3] < 1, roughness: .78, metalness: surface.type === 'mesh' ? .16 : 0 });
      const mesh = new THREE.Mesh(geometry(surface), material);
      mesh.position.fromArray(surface.position);
      mesh.quaternion.fromArray(surface.quaternion);
      mesh.castShadow = surface.type !== 'plane';
      mesh.receiveShadow = true;
      const body = this.bodies.get(surface.body);
      if (!body) throw Error('A scene surface has no body.');
      const id = [...this.robotBodies].find(([id, root]) => root === surface.body || body.name.startsWith(`${id}/`))?.[0];
      if (id) mesh.userData.robotID = id;
      body.add(mesh);
    }
    for (const id of this.robotBodies.keys()) {
      const marker = new THREE.Mesh(new THREE.RingGeometry(.39, .42, 48), new THREE.MeshBasicMaterial({ color: '#a6e8cd', transparent: true, opacity: .8, side: THREE.DoubleSide, depthWrite: false }));
      marker.visible = false;
      this.markers.set(id, marker);
      this.world.add(marker);
      const label = document.createElement('span');
      label.className = 'robot-label';
      label.textContent = id;
      this.labels.set(id, label);
      this.labelHost.append(label);
    }
    this.revision = value.scene_revision;
    this.status.hidden = true;
    this.setSelection(this.selection);
    this.paint();
  }

  setSelection(ids) {
    this.selection = new Set(ids);
    for (const [id, marker] of this.markers) marker.visible = this.selection.has(id);
    for (const [id, label] of this.labels) label.classList.toggle('selected', this.selection.has(id));
    this.paint();
  }

  apply(state) {
    if (state.scene_revision !== this.revision) return false;
    const positions = state.body_positions, quaternions = state.body_quaternions_xyzw;
    if (!Array.isArray(positions) || !Array.isArray(quaternions) || positions.length !== this.bodies.size * 3 || quaternions.length !== this.bodies.size * 4 || !positions.every(Number.isFinite) || !quaternions.every(Number.isFinite)) throw Error('Invalid physics snapshot.');
    for (const [id, body] of this.bodies) {
      body.position.fromArray(positions, id * 3);
      body.quaternion.fromArray(quaternions, id * 4);
    }
    this.robotState = state.robots || {};
    for (const [id, marker] of this.markers) {
      const body = this.bodies.get(this.robotBodies.get(id));
      marker.position.set(body.position.x, body.position.y, .014);
      this.labels.get(id).textContent = this.robotState[id]?.name || id;
    }
    this.paint(); // Also paint on receipt when Safari suspends animation frames.
    return true;
  }

  resize() {
    const { width, height } = this.canvas.parentElement.getBoundingClientRect();
    if (!width || !height) return;
    this.camera.aspect = width / height;
    this.camera.updateProjectionMatrix();
    this.renderer.setSize(width, height, false);
    this.paint();
  }

  paint() {
    if (!this.renderer) return;
    const width = this.canvas.clientWidth, height = this.canvas.clientHeight;
    for (const [id, label] of this.labels) {
      const body = this.bodies.get(this.robotBodies.get(id));
      this.projected.copy(body.position);
      this.projected.z += this.robotState[id]?.kind === 'drone' ? .3 : .55;
      this.projected.project(this.camera);
      label.hidden = this.projected.z > 1 || this.projected.z < -1 || Math.abs(this.projected.x) > 1 || Math.abs(this.projected.y) > 1;
      label.style.left = `${(this.projected.x * .5 + .5) * width}px`;
      label.style.top = `${(-this.projected.y * .5 + .5) * height}px`;
    }
    this.renderer.render(this.scene, this.camera);
  }
}
