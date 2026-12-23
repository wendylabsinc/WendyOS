import * as THREE from "./vendor/three.module.js";
import { SandboxViewer } from "./viewer.js";

const el = (id) => document.getElementById(id);
const canvas = document.querySelector("canvas");
const menu = el("menu");
let state,
  viewer,
  placement = false,
  importPending = false,
  sceneRevision = "";
const ray = new THREE.Raycaster();
let pollingError = false;
const show = (text, transient = false) => {
  pollingError = transient;
  el("msg").textContent = text;
};
const actions = (item) =>
  state.skills.filter((skill) => skill.kinds.includes(item.kind));
const node = (tag, text) =>
  Object.assign(document.createElement(tag), { textContent: text });

async function request(path, data) {
  const response = await fetch(
    path,
    data === undefined
      ? { cache: "no-store", signal: AbortSignal.timeout(8000) }
      : {
          method: "POST",
          signal: AbortSignal.timeout(8000),
          headers: { "Content-Type": "application/json", "X-Twin-Task": "1" },
          body: JSON.stringify(data),
        },
  );
  let value;
  try {
    value = JSON.parse(await response.text());
  } catch {
    throw Error(response.ok
      ? "The simulator returned an invalid response. Try again."
      : `Simulator unavailable (HTTP ${response.status}). Waiting to reconnect.`);
  }
  if (!response.ok) throw Error(value?.error || `Simulator request failed (HTTP ${response.status}).`);
  return value;
}
async function action(path, data = {}) {
  menu.hidden = true;
  try {
    const result = await request("/tasks/" + path, {
      ...data,
      archive: path === "stop" ? undefined : state?.room.archive,
    });
    show("");
    await refresh();
    return result;
  } catch (e) {
    show(e.message);
  }
}
function objectMenu(item, x, y) {
  if (!item || item.picked) return;
  menu.replaceChildren(node("strong", item.name));
  for (const skill of actions(item)) {
    const button = node("button", skill.name);
    button.disabled = state.busy;
    button.onclick = () => {
      action("run", {
        command: skill.id,
        target: item.id,
        controller: el("controller").value,
      });
    };
    menu.append(button);
  }
  const move = node("button", "Move to reachable edge");
  move.disabled = state.busy || state.recording;
  move.onclick = () => action("move-to-edge", { target: item.id });
  menu.append(move);
  menu.hidden = false;
  menu.style.left =
    Math.max(0, Math.min(x, innerWidth - menu.offsetWidth - 6)) + "px";
  menu.style.top =
    Math.max(0, Math.min(y, innerHeight - menu.offsetHeight - 6)) + "px";
}
function hits(event) {
  if (!viewer) return [];
  const r = canvas.getBoundingClientRect();
  ray.setFromCamera(
    new THREE.Vector2(
      ((event.clientX - r.left) / r.width) * 2 - 1,
      1 - ((event.clientY - r.top) / r.height) * 2,
    ),
    viewer.camera,
  );
  return ray
    .intersectObjects(viewer.world.children, true)
    .filter((h) => h.object.visible);
}
canvas.oncontextmenu = (event) => {
  event.preventDefault();
  const hit = hits(event)[0];
  const match = /^(?:can|lid)_(\d+)$/.exec(hit?.object.name ?? "");
  if (match)
    objectMenu(
      state.items.find((i) => i.slot === Number(match[1])),
      event.clientX,
      event.clientY,
    );
  else menu.hidden = true;
};
function placing(on) {
  placement = on;
  el("place").textContent = on ? "Cancel placement" : "Place Coke can";
  canvas.style.cursor = on ? "crosshair" : "grab";
}
let choosingSpawn = false,
  spawnCell;
function localizationMode() {
  const native = el("locBackend").value === "native";
  for (const mode of ["explore", "scan"])
    el("locObservation").querySelector(`[value="${mode}"]`).disabled = !native;
  if (!native && ["explore", "scan"].includes(el("locObservation").value))
    el("locObservation").value = "stationary";
  el("locModeHelp").textContent = el("locObservation").value === "explore"
    ? "The standard WendyOS search chooses turns and short moves using observed clear floor. Stop ends the cycle immediately."
    : el("locObservation").value === "scan"
      ? "The standard WendyOS cycle turns in 60° steps and matches each new view. It ends on confidence, a complete scan or a motion limit."
    : native
      ? "Observe in place or use the same 40 cm movement as the demo localizer for comparison."
      : "The demo localizer supports stationary observations and the prescribed 40 cm movement. The full autonomous cycle is available with WendyOS twin.";
}
el("locBackend").onchange = localizationMode;
el("locObservation").onchange = localizationMode;
localizationMode();
el("spawn").onchange = () => {
  choosingSpawn = el("spawn").value === "manual";
  el("markSpawn").hidden = el("headingLabel").hidden = !choosingSpawn;
  el("seedLabel").hidden = choosingSpawn;
  el("spawnHelp").hidden = el("spawn").value !== "auto";
  if (choosingSpawn) {
    placing(false);
    show("Click a clear point on the room floor.");
  }
};
el("markSpawn").onclick = () => {
  choosingSpawn = true;
  show("Click a clear point on the room floor.");
};
el("localize").onclick = () => {
  const manual = el("spawn").value === "manual";
  if (manual && !spawnCell) {
    show("Select a starting point on the floor.");
    return;
  }
  choosingSpawn = false;
  action("run", {
    command: "localize",
    placement: manual ? "manual" : el("spawn").value === "seed" ? "random" : "auto",
    seed: manual ? 0 : Number(el("seed").value),
    cell: manual ? spawnCell : null,
    heading_deg: manual ? Number(el("heading").value) : null,
    backend: el("locBackend").value,
    noise: el("locNoise").value,
    strategy: el("locObservation").value,
  });
};
canvas.onclick = async (event) => {
  menu.hidden = true;
  if (choosingSpawn && state) {
    const floor = hits(event)[0];
    if (floor?.object.name !== "floor") {
      show("Click the floor between the furniture.");
      return;
    }
    const step = state.room.step;
    const c = [
      Math.round(floor.point.x / step),
      Math.round(floor.point.y / step),
    ];
    if (!state.room.cells.some((p) => p[0] === c[0] && p[1] === c[1])) {
      show("Choose a point with walking clearance.");
      return;
    }
    spawnCell = c;
    choosingSpawn = false;
    el("markSpawn").textContent =
      c.map((v) => (v * step).toFixed(1)).join(", ") + " m · change";
    show("Starting position selected.");
    return;
  }
  if (!placement || !state) return;
  const hit = hits(event)[0];
  const idx = /^project_surface_(\d+)$/.exec(hit?.object.name ?? "");
  const b = idx && state.room.boxes[Number(idx[1])];
  if (
    !b ||
    !state.surfaces.includes(b.name) ||
    Math.abs(hit.point.z - (b.z + b.size[2])) > 0.015
  ) {
    show("Click the upper face of a desk or cabinet.");
    return;
  }
  const dx = hit.point.x - b.x,
    dy = hit.point.y - b.y,
    c = Math.cos(b.a),
    s = Math.sin(b.a);
  const uv = [
    (dx * c + dy * s) / (b.size[0] - 0.033),
    (-dx * s + dy * c) / (b.size[1] - 0.033),
  ];
  if (await action("place", { surface: b.name, uv })) {
    placing(false);
    show("Can placed on " + b.name);
  }
};
document.addEventListener("pointerdown", (e) => {
  if (!menu.contains(e.target)) menu.hidden = true;
});
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape") {
    menu.hidden = true;
    choosingSpawn = false;
    placing(false);
  }
});
el("place").onclick = () => placing(!placement);
el("run").onclick = () =>
  action("run", {
    command: el("command").value,
    controller: el("controller").value,
  });
el("command").onkeydown = (event) => {
  if (event.key === "Enter") el("run").click();
};
el("stop").onclick = () => action("stop");
el("reset").onclick = () => action("reset");
el("record").onclick = () =>
  action(state.recording ? "finish-recording" : "record");
el("stream").textContent = "ws://" + location.hostname + ":8765";
el("upload").onchange = async (event) => {
  const file = event.target.files[0];
  if (!file) return;
  importPending = true;
  el("importStatus").textContent = "Importing " + file.name;
  try {
    const resp = await fetch("/tasks/import", {
      method: "POST",
      headers: {
        "X-Twin-Task": "1",
        "Content-Type": "application/octet-stream",
      },
      body: file,
    });
    const data = await resp.json();
    if (!resp.ok) throw Error(data.error);
    el("importStatus").textContent = "Imported " + data.name;
    await refresh();
  } catch (e) {
    el("importStatus").textContent = e.message;
  } finally {
    importPending = false;
    event.target.value = "";
  }
};
let itemSignature = "";
async function refresh() {
  const firstLoad = state === undefined;
  state = await request("/api/twin");
  const s = state;
  if (firstLoad && (s.robot || "g1") === "g1") {
    el("locObservation").value = "scan";
    el("locNoise").value = "baseline";
    localizationMode();
  }
  el("stream").textContent = "ws://" + location.hostname + ":" + (s.foxglove_port || 8765);
  el("site").textContent = s.room.name + " · WendyOS " + (s.robot || "g1").toUpperCase();
  if (sceneRevision !== s.room.revision) {
    sceneRevision = s.room.revision;
    spawnCell = undefined;
    itemSignature = "";
    el("bag").replaceChildren();
    delete el("bag").dataset.id;
    menu.hidden = true;
  }
  const signature = JSON.stringify([
    s.room.revision,
    s.items.map((i) => [i.id, i.location, i.picked]),
    s.busy,
  ]);
  if (signature !== itemSignature) {
    itemSignature = signature;
    el("commands").replaceChildren(
      ...[
        ...Object.keys(s.room.goals).map((a) => "walk to " + a),
        ...s.items.filter((i) => !i.picked).map((i) => "pick up " + i.name),
      ].map((v) => node("option", v)),
    );
    el("items").replaceChildren(
      ...s.items.map((item) => {
        const btn = node("button", item.name + " · " + item.location);
        btn.disabled = item.picked || s.busy;
        btn.onclick = () => {
          const r = btn.getBoundingClientRect();
          objectMenu(item, r.left, r.bottom);
        };
        btn.oncontextmenu = (e) => {
          e.preventDefault();
          objectMenu(item, e.clientX, e.clientY);
        };
        return btn;
      }),
    );
  }
  el("run").disabled = el("localize").disabled = s.busy;
  el("doorwaySection").hidden = !s.capabilities?.doorways;
  el("doorwayRun").disabled = s.busy;
  el("locBackend").querySelector('[value="demo"]').disabled = s.robot === "go2";
  if (s.robot === "go2") el("locBackend").value = "native";
  const scores = s.localization_scores || [];
  const history = el("scoreHistory");
  const historyId = s.room.archive + (scores.at(-1)?.id || "");
  if (history.dataset.id !== historyId) {
    history.dataset.id = historyId;
    history.hidden = !scores.length;
    const metric = (v, n, unit) => (v == null ? "—" : v.toFixed(n) + unit);
    el("locScores").tBodies[0].replaceChildren(
      ...scores.toReversed().map((r) => {
        const row = document.createElement("tr");
        const outcome =
          r.status === "stopped"
            ? "stopped"
            : r.confident
              ? r.localization_passed
                ? "pass"
                : "wrong"
              : r.status === "failed" ? "failed" : "unsure";
        for (const value of [
          (r.backend || "custom") + "/" + (r.noise?.profile || "baseline") + (["explore", "scan"].includes(r.strategy) ? "/" + r.strategy : r.strategy === "viewpoints" ? "/moving" : ""),
          r.seed,
          outcome,
          metric(r.time_to_confidence_s, 1, "s"),
          metric(r.position_error_m, 2, "m"),
          metric(r.heading_error_deg, 1, "°"),
        ])
          row.append(node("td", value));
        return row;
      }),
    );
  }
  const loc = s.last?.action === "localize" ? s.last : null;
  const noiseRun = loc?.noise ? loc : scores.at(-1);
  const noise = noiseRun?.noise;
  el("locNoiseValues").textContent = noise
    ? `Latest episode (${noise.profile}, seed ${noise.seed}): LiDAR range σ ${(noise.lidar_range_std_m * 100).toFixed(2)} cm, scale bias ${(noise.lidar_range_scale_bias * 100).toFixed(2)}%, dropout ${(noise.lidar_dropout_probability * 100).toFixed(2)}%. ` +
      `Odometry scale bias ${(noise.odom_distance_scale_bias * 100).toFixed(2)}%, XY drift ${(Math.hypot(...noise.odom_drift_xy_mps) * 1000).toFixed(2)} mm/s, yaw drift ${(noise.odom_yaw_drift_radps * 180 / Math.PI).toFixed(3)}°/s. ` +
      `Camera pixel σ ${noise.camera_pixel_std_levels.toFixed(2)} levels.`
    : "Actual sampled noise values appear when an episode starts.";
  if (loc) {
    const parts = [(loc.backend || "custom") + " · " + (loc.noise?.profile || "baseline"),
      loc.status === "running" ? loc.phase || loc.status : loc.status + " · " + (loc.phase || "Localization")];
    if (loc.time_to_confidence_s != null) {
      parts.push(
        loc.time_to_confidence_s.toFixed(2) +
          " s to confidence · " +
          loc.position_error_m.toFixed(2) +
          " m position error · " +
          loc.heading_error_deg.toFixed(1) +
          "° heading error",
      );
    } else if (loc.match) {
      parts.push(
        loc.match.reason +
          " · " +
          (loc.backend === "native" ? "" : (loc.match.margin ?? 0).toFixed(2) + " lead over next pose"),
      );
    }
    if (loc.match?.wall_cells != null)
      parts.push(loc.match.wall_cells + " structural wall cells");
    if (loc.preparation?.ready)
      parts.push("Automatic start verified from live LiDAR");
    if (loc.motion_cycle)
      parts.push((loc.motion_cycle.turns ?? 0) + " turn attempts · " + (loc.motion_cycle.moves ?? 0) + " viewpoint attempts");
    if (loc.goal_error_m != null)
      parts.push(loc.goal_error_m.toFixed(2) + " m from destination");

    if (loc.error) parts.push(loc.error);
    el("locResult").textContent = parts.join("\n");
  } else el("locResult").textContent = "";
  el("place").disabled = s.busy || !s.capabilities?.manipulation;
  el("reset").disabled = s.busy;
  el("record").textContent = s.recording
    ? "Finish recording"
    : "Record all ROS 2 topics";
  if (s.last) {
    const t = s.last;
    if (t.action === "doorway") {
      el("site").textContent = (s.busy ? "Synthetic doorway fixture" : s.room.name) + " · WendyOS Go2";
    }
    const detail = t.action === "doorway"
      ? " · " + (t.arrived ? "arrived" : t.refusal || t.error || "running") + " · " + (t.actions?.length || 0) + " actions"
      : t.metrics
      ? " · " +
        t.metrics.maximum_lift_m.toFixed(3) +
        " m lift · " +
        t.metrics.longest_lifted_hand_contact_s.toFixed(2) +
        " s held"
      : t.error_m != null
        ? " · " + t.error_m.toFixed(2) + " m from goal"
        : "";
    el("result").textContent =
      t.status +
      " · " +
      (t.phase || t.action) +
      detail +
      (t.error ? " · " + t.error : "");
  } else el("result").textContent = "";
  if (s.bag && el("bag").dataset.id !== s.bag) {
    el("bag").dataset.id = s.bag;
    el("bag").replaceChildren(
      ...s.bag_files.map((f) => {
        const a = node(
          "a",
          f.endsWith(".db3")
            ? "Download " + f.slice(-9) + " "
            : "Download metadata",
        );
        a.href = "/bags/" + s.bag + "/" + f;
        return a;
      }),
    );
  }
}
try {
  class TwinViewer extends SandboxViewer {
    resetView() {
      const robot = this.bodies[this.robotIndex];
      this.controls.target.copy(robot.position);
      this.camera.position
        .copy(robot.position)
        .add(new THREE.Vector3(2.4, -2.6, 1.8));
      this.controls.update();
    }
    acceptState(sample) {
      super.acceptState(sample);
      const task = state?.last;
      if (!this.estimateMarker) {
        this.estimateMarker = new THREE.ArrowHelper(
          new THREE.Vector3(1, 0, 0),
          new THREE.Vector3(),
          0.48,
          0x21cdd2,
          0.13,
          0.09,
        );
        this.scene.add(this.estimateMarker);
      }
      const estimate = task?.action === "localize" && task.estimate;
      this.estimateMarker.visible = Boolean(estimate);
      if (estimate) {
        this.estimateMarker.position.set(estimate[0], estimate[1], 0.1);
        this.estimateMarker.setDirection(
          new THREE.Vector3(Math.cos(estimate[2]), Math.sin(estimate[2]), 0),
        );
      }

      const item = state?.items.find((i) => i.id === task?.target);
      if (!item || !task.phase || task.action !== "g1-can-pickup") return;
      const phase = task.phase.startsWith("Walking") ? "approach" : "hand";
      const shot = task.id + phase;
      if (shot === this.shot) return;
      const pelvis = new THREE.Vector3().fromArray(
        sample.positions,
        3 * this.robotIndex,
      );
      const index = this.bodies.findIndex(
        (body) => body.name === "loose_" + item.slot,
      );
      if (index < 0) return;
      const can = new THREE.Vector3().fromArray(sample.positions, 3 * index);
      const focus = pelvis.clone().lerp(can, phase === "hand" ? 0.7 : 0.5);
      const direction = can.clone().sub(pelvis);
      direction.z = 0;
      direction.normalize();
      // Look across the aisle at the working (right) hand.
      const distance =
        phase === "hand" ? 1.15 : Math.max(2.4, pelvis.distanceTo(can) * 1.4);
      this.controls.target.copy(focus);
      this.camera.position
        .copy(focus)
        .add(
          new THREE.Vector3(
            direction.y * distance - direction.x * 0.25,
            -direction.x * distance - direction.y * 0.25,
            phase === "hand" ? 0.55 : 1.05,
          ),
        );
      this.controls.update();
      this.needsFraming = false;
      this.shot = shot;
    }
    loadScene(model) {
      super.loadScene(model);
      for (const [i, b] of (state?.room.boxes || []).entries()) {
        const mesh = this.world.getObjectByName("project_surface_" + i);
        if (!mesh) continue;
        if (b.category === "Wall" || b.category === "Window") {
          mesh.material.transparent = true;
          mesh.material.opacity = 0.12;
          mesh.castShadow = false;
          mesh.raycast = () => {};
          mesh.material.depthWrite = false;
        } else
          mesh.material.color.set(
            ["Table", "Storage", "Desk"].includes(b.category)
              ? "#bfa77a"
              : "#739186",
          );
      }
    }
  }
  await refresh();
  viewer = new TwinViewer(canvas, el("sceneStatus"));
} catch (e) {
  el("sceneStatus").textContent = e.message;
}
async function poll() {
  try {
    if (!document.hidden && !importPending) {
      await refresh();
      if (pollingError) show("");
    }
  } catch (e) {
    show(e.message, true);
  }
  setTimeout(poll, 750);
}
poll();

const camera = el("camera");
el("cameraToggle").onclick = () => {
  const collapsed = !camera.hidden;
  camera.hidden = collapsed;
  el("cameraPip").classList.toggle("collapsed", collapsed);
  el("cameraToggle").textContent = collapsed ? "Expand" : "Collapse";
  el("cameraToggle").setAttribute("aria-expanded", String(!collapsed));
};
let cameraVisible = false;
new IntersectionObserver(([entry]) => {
  cameraVisible = entry.isIntersecting;
}).observe(camera);
async function cameraFrame() {
  if (!document.hidden && cameraVisible) {
    camera.src = "/camera.jpg?t=" + Date.now();
    try {
      await camera.decode();
    } catch {}
  }
  setTimeout(cameraFrame, cameraVisible ? 130 : 600);
}
cameraFrame();

el("doorwayRun").onclick = () => action("run", {command: "doorway", scenario: el("doorwayScenario").value, motion_profile: el("doorwayMotion").value});
