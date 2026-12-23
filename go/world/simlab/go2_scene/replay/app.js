import { validateTrial } from 'replay-trial'
import * as THREE from 'three'
import { OrbitControls } from 'orbit-controls'
const $ = (id) => document.getElementById(id)
const prettify = {
  ip_camera: 'IP camera',
  esp32_sensorlink: 'ESP32 SensorLink',
  go2_front: 'Go2 front camera'
}

function start(data) {
  const { robotBody } = data
  let frames, actions, startTime, seconds, cumulative
  const canvas = $('stage')
  const renderer = new THREE.WebGLRenderer({
    canvas,
    antialias: true,
    alpha: false,
    powerPreference: 'high-performance'
  })
  renderer.setPixelRatio(Math.min(window.devicePixelRatio || 1, 1.6))
  renderer.shadowMap.enabled = true
  renderer.shadowMap.type = THREE.PCFSoftShadowMap
  renderer.outputColorSpace = THREE.SRGBColorSpace
  const world = new THREE.Scene()
  world.background = new THREE.Color('#293832')
  world.fog = new THREE.FogExp2('#425149', 0.033)
  const hemisphere = new THREE.HemisphereLight(0xfff9e8, 0xb2c3ac, 1.65)
  hemisphere.position.set(0, 0, 12)
  world.add(hemisphere)
  const sun = new THREE.DirectionalLight(0xffebc6, 2.25)
  sun.position.set(-3, -6, 9)
  sun.castShadow = true
  sun.shadow.mapSize.set(2048, 2048)
  Object.assign(sun.shadow.camera, { left: -7, right: 7, top: 7, bottom: -7, near: 0.2, far: 28 })
  sun.shadow.bias = -0.00025
  sun.shadow.normalBias = 0.008
  world.add(sun)
  const fill = new THREE.DirectionalLight(0xc8e5fa, 0.6)
  fill.position.set(3, 4, 5)
  world.add(fill)
  const bodies = data.bodies.map((name) => {
    let group = new THREE.Group()
    group.name = name
    world.add(group)
    return group
  })
  const assets = new Map(
    Object.entries(data.meshes).map(([key, mesh]) => {
      const geometry = new THREE.BufferGeometry()
      geometry.setAttribute('position', new THREE.Float32BufferAttribute(mesh.vertices, 3))
      geometry.setIndex(mesh.indices)
      geometry.computeVertexNormals()
      return [key, geometry]
    })
  )
  for (const g of data.geoms) {
    const [x, y, z] = g.size
    let geometry
    switch (g.type) {
      case 'mesh':
        geometry = assets.get(String(g.mesh))
        break
      case 'plane':
        geometry = new THREE.PlaneGeometry(x ? x * 2 : 36, y ? y * 2 : 36)
        break
      case 'box':
        geometry = new THREE.BoxGeometry(x * 2, y * 2, z * 2)
        break
      case 'sphere':
        geometry = new THREE.SphereGeometry(x, 20, 14)
        break
      case 'ellipsoid':
        geometry = new THREE.SphereGeometry(1, 24, 14).scale(x, y, z)
        break
      case 'cylinder':
        geometry = new THREE.CylinderGeometry(x, x, y * 2, 30).rotateX(Math.PI / 2)
        break
      case 'capsule':
        geometry = new THREE.CapsuleGeometry(x, y * 2, 5, 20).rotateX(Math.PI / 2)
        break
      default:
        throw Error('Unsupported MuJoCo geometry: ' + g.type)
    }
    if (!geometry) throw Error('Missing mesh ' + g.mesh)
    const c = new THREE.Color().setRGB(g.rgba[0], g.rgba[1], g.rgba[2], THREE.SRGBColorSpace)
    const m = new THREE.MeshStandardMaterial({
      color: c,
      roughness: 0.78,
      metalness: 0.04,
      transparent: g.rgba[3] < 1,
      opacity: g.rgba[3],
      side: g.type === 'plane' ? THREE.DoubleSide : THREE.FrontSide
    })
    const mesh = new THREE.Mesh(geometry, m)
    mesh.castShadow = g.type !== 'plane'
    mesh.receiveShadow = true
    mesh.position.fromArray(g.pos)
    mesh.quaternion.fromArray(g.quat)
    mesh.name = g.name || g.type
    bodies[g.body].add(mesh)
  }
  const robot = bodies[robotBody]
  const views = {}
  const orbitCamera = new THREE.PerspectiveCamera(46, 1, 0.025, 90)
  orbitCamera.up.set(0, 0, 1)
  const controls = new OrbitControls(orbitCamera, canvas)
  controls.enableDamping = true
  controls.dampingFactor = 0.13
  controls.minDistance = 0.38
  controls.maxDistance = 16
  controls.maxPolarAngle = Math.PI * 0.485
  controls.screenSpacePanning = false
  let camera = orbitCamera,
    selected = 'follow',
    elapsed = 0,
    lastTick = 0,
    playing = false,
    needsRender = true
  const cameraMenu = $('camera-menu')
  for (const c of data.cameras.filter((c) => Object.hasOwn(prettify, c.name))) {
    const cam = new THREE.PerspectiveCamera(c.fovy, c.name === 'ip_camera' ? 16 / 9 : 4 / 3, 0.018, 90)
    cam.position.fromArray(c.pos)
    cam.quaternion.fromArray(c.quat)
    bodies[c.body].add(cam)
    views[c.name] = cam
    const button = document.createElement('button')
    button.type = 'button'
    button.className = 'view'
    button.dataset.view = c.name
    button.setAttribute('aria-pressed', 'false')
    const icon = document.createElement('i')
    icon.className = 'dot'
    button.append(icon, document.createTextNode(prettify[c.name]))
    cameraMenu.append(button)
  }
  const transformed = new THREE.Vector3(),
    nextQuat = new THREE.Quaternion(),
    nextPos = new THREE.Vector3()
  const range = $('scrub')
  $('engine').textContent = 'MuJoCo ' + data.mujocoVersion + ' · 3D replay'
  function selectRecording(recorded, steps) {
    frames = recorded
    actions = steps
    startTime = frames[0].t
    seconds = frames.at(-1).t - startTime
    cumulative = [0]
    for (let i = 1; i < frames.length; i++) {
      const a = frames[i - 1].poses[robotBody],
        b = frames[i].poses[robotBody]
      cumulative.push(cumulative.at(-1) + Math.hypot(a[0] - b[0], a[1] - b[1]))
    }
    const rate = (frames.length - 1) / seconds
    $('rate').textContent = Number(rate.toFixed(1)) + ' Hz'
    range.max = seconds
    elapsed = 0
    changePlaying(false)
    $('action').hidden = !steps
    $('walk').hidden = !steps
  }
  selectRecording(data.frames, null)
  let initialized = false
  const format = (t) => Math.floor(t / 60) + ':' + (t % 60).toFixed(1).padStart(4, '0')
  function pose(t) {
    const stamp = startTime + t
    let left = 0,
      right = frames.length - 1
    while (right - left > 1) {
      const mid = (left + right) >> 1
      if (frames[mid].t <= stamp) left = mid
      else right = mid
    }
    const a = frames[left],
      b = frames[right],
      p = Math.min(1, Math.max(0, (stamp - a.t) / (b.t - a.t)))
    const previous = transformed.copy(robot.position)
    for (let j = 0; j < bodies.length; j++) {
      const aa = a.poses[j],
        bb = b.poses[j],
        body = bodies[j]
      body.position.fromArray(aa).lerp(nextPos.fromArray(bb), p)
      body.quaternion.fromArray(aa, 3).slerp(nextQuat.fromArray(bb, 3), p)
    }
    if (initialized && selected === 'follow') {
      previous.sub(robot.position)
      orbitCamera.position.sub(previous)
      controls.target.sub(previous)
    }
    if (actions) {
      const step = actions.find((a) => a.start_s <= t && t < a.end_s)
      $('action').textContent = ' · ' + (step ? step.action.replaceAll('_', ' ') : 'settling')
    }
    initialized = true
    range.value = t
    $('clock').textContent = format(t) + ' / ' + format(seconds)
    $('distance').textContent =
      (cumulative[left] + (cumulative[right] - cumulative[left]) * p).toFixed(2) + ' m'
    needsRender = true
  }
  function view(key) {
    selected = key
    camera = views[key] || orbitCamera
    controls.enabled = camera === orbitCamera
    if (controls.enabled) {
      const target = key === 'follow' ? robot.position.clone() : overview.target.clone()
      const delta = key === 'follow' ? new THREE.Vector3(1.08, -1.3, 0.72) : overview.delta
      controls.reset()
      controls.target.copy(target)
      orbitCamera.position.copy(target).add(delta)
      controls.update()
    }
    $('hint').textContent = controls.enabled
      ? 'Drag to orbit · Scroll to zoom · Right-drag to pan'
      : 'Simulated camera · ' + camera.fov.toFixed(0) + '° vertical field of view'
    document.querySelectorAll('button[data-view]').forEach((b) => {
      b.setAttribute('aria-pressed', String(b.dataset.view === key))
      if (b.dataset.view === key) $('viewname').textContent = b.textContent
    })
    resize()
    needsRender = true
  }
  const box = new THREE.Box3()
  // Fit the room geometry; omit the infinite floor plane. The open side of
  // the room faces -Y so the elevated orbit looks over the scene through it.
  pose(0)
  world.updateMatrixWorld(true)
  for (const geom of data.geoms) {
    if (geom.type === 'plane' || geom.body === robotBody) continue
    for (const mesh of bodies[geom.body].children) {
      if (mesh.isMesh && mesh.name === (geom.name || geom.type)) box.expandByObject(mesh)
    }
  }
  const center = box.getCenter(new THREE.Vector3())
  const extent = box.getSize(new THREE.Vector3())
  const radius = Math.max(3, Math.min(12, Math.max(extent.x, extent.y) * 1.08))
  const overview = {
    target: new THREE.Vector3(center.x, center.y, Math.max(0.15, Math.min(1.5, center.z * 0.7))),
    delta: new THREE.Vector3(radius * 0.48, -radius * 0.87, radius * 0.73)
  }
  function resize() {
    const width = Math.max(1, Math.floor(canvas.clientWidth)),
      height = Math.max(1, Math.floor(canvas.clientHeight))
    renderer.setSize(width, height, false)
    if (camera === orbitCamera) {
      camera.aspect = width / height
      renderer.setViewport(0, 0, width, height)
    } else {
      // Preserve the optical frustum and letterbox it on different displays.
      let w = width,
        h = width / camera.aspect
      if (h > height) {
        h = height
        w = h * camera.aspect
      }
      renderer.setViewport(
        Math.round((width - w) / 2),
        Math.round((height - h) / 2),
        Math.round(w),
        Math.round(h)
      )
    }
    camera.updateProjectionMatrix()
    needsRender = true
  }
  function changePlaying(on) {
    playing = on
    $('playing').setAttribute('aria-label', on ? 'Pause replay' : 'Play replay')
    $('playing').querySelector('span').textContent = on ? 'Pause' : 'Play'
    $('symbol').firstElementChild.setAttribute('d', on ? 'M3 2h4v12H3zm6 0h4v12H9z' : 'M4 2l9 6-9 6z')
  }
  $('playing').onclick = () => {
    if (!playing && elapsed >= seconds) {
      elapsed = 0
      pose(elapsed)
    }
    changePlaying(!playing)
    lastTick = performance.now()
  }
  let revision = 0
  $('load').onclick = () => $('trialFile').click()
  $('walk').onclick = () => {
    revision++
    selectRecording(data.frames, null)
    pose(0)
    $('fileStatus').textContent = 'Inspection walk'
    delete $('fileStatus').dataset.error
  }
  $('trialFile').onchange = async (event) => {
    const file = event.target.files[0]
    event.target.value = ''
    if (!file) return
    const requested = ++revision
    try {
      if (file.size > 16 * 1024 * 1024) throw Error('Trial exceeds the 16 MB limit.')
      const trial = validateTrial(JSON.parse(await file.text()), data)
      if (requested !== revision) return
      selectRecording(trial.frames, trial.actions)
      pose(0)
      $('fileStatus').textContent =
        file.name + ' · ' + trial.actions.map((s) => s.action.replaceAll('_', ' ')).join(' → ')
      delete $('fileStatus').dataset.error
    } catch (e) {
      if (requested === revision) {
        $('fileStatus').textContent = 'Could not load trial. ' + e.message
        $('fileStatus').dataset.error = ''
      }
    }
  }
  range.oninput = () => {
    changePlaying(false)
    elapsed = Number(range.value)
    pose(elapsed)
  }
  document.querySelectorAll('button[data-view]').forEach((b) => (b.onclick = () => view(b.dataset.view)))
  controls.addEventListener('change', () => {
    needsRender = true
  })
  new ResizeObserver(resize).observe(canvas)
  view('follow')
  canvas.addEventListener('webglcontextlost', (event) => {
    event.preventDefault()
    changePlaying(false)
    $('failure').textContent = '3D graphics paused. Reload this file to restore the scene.'
    $('failure').hidden = false
  })
  renderer.setAnimationLoop((now) => {
    if (playing) {
      elapsed = Math.min(seconds, elapsed + Math.max(0, (now - lastTick) / 1000))
      pose(elapsed)
      if (elapsed === seconds) changePlaying(false)
    }
    lastTick = now
    if (controls.enabled) controls.update()
    if (needsRender) {
      renderer.render(world, camera)
      needsRender = false
    }
  })
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) changePlaying(false)
  })
}
try {
  start(JSON.parse($('scene-data').textContent))
} catch (e) {
  console.error(e)
  $('playing').disabled = true
  $('scrub').disabled = true
  $('failure').hidden = false
  $('failure').textContent =
    'The 3D viewer could not start. Open this file in a browser with WebGL 2 enabled. ' + e.message
}
