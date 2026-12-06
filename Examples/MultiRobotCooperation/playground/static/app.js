// Pure state helpers are exported so Stop fencing and edit/selection rules can
// be tested without a browser or a simulation process.
export class ResponseBarrier {
  constructor() { this.version = 0; }
  capture() { return this.version; }
  invalidate() { this.version += 1; }
  accepts(version) { return version === this.version; }
}

export function selectedRobots(state, selection) {
  return [...selection].filter(id => Object.hasOwn(state?.robots || {}, id));
}

export function defaultName(kind, robots) {
  const taken = new Set(Object.values(robots || {}).map(robot => robot.name.toLocaleLowerCase()));
  const prefix = kind === 'drone' ? 'Drone' : 'Go2';
  let number = 1;
  while (taken.has(`${prefix} ${number}`.toLocaleLowerCase())) number += 1;
  return `${prefix} ${number}`;
}

export function taskReceipts(task) {
  const result = task?.result;
  if (!result || typeof result !== 'object') return [];
  const receipts = [];
  if (task.action === 'observe') {
    const robot = Array.isArray(result.robots) ? result.robots.find(value => value.id === task.robot_id) : null;
    const estimate = robot?.estimate, position = estimate?.position_m;
    if (estimate?.available === true && Array.isArray(position) && position.length === 3 && position.every(Number.isFinite)) {
      let text = `Estimated position at observation: (${position.map(value => value.toFixed(2)).join(', ')}) m.`;
      if (Number.isFinite(estimate.confidence)) text += ` Fit score ${estimate.confidence.toFixed(2)}.`;
      receipts.push(text);
    } else receipts.push('Estimated position at observation: unknown.');
  }
  if (Number.isFinite(result.distance_m) && result.distance_m >= 0) receipts.push(`Reported distance to target: ${result.distance_m.toFixed(2)} m.`);
  if (result.landed === true) receipts.push('Landed.');
  return receipts;
}

export function controlState(state, options) {
  const ids = selectedRobots(state, options.selection);
  const jobs = [...(state?.prompt_jobs || []), ...(options.pendingJobs || [])];
  const active = jobs.some(job => ['planning', 'running'].includes(job.status));
  const selectedBusy = jobs.some(job => ['planning', 'running'].includes(job.status) && job.robot_ids.some(id => ids.includes(id)));
  const ready = Boolean(options.connected && options.token && state?.generation && !options.stopBusy && !options.stopUnconfirmed);
  const edit = ready && state.can_edit === true && !active && !options.editBusy && !options.promptBusy;
  return {
    ids, edit,
    spawn: edit && Object.keys(state.robots).length < options.maxRobots,
    remove: edit && ids.length === 1,
    send: ready && !options.editBusy && !options.promptBusy && !selectedBusy && ids.length > 0 && Boolean(options.prompt.trim()),
  };
}

export function suggestions(context, ids, commandMode) {
  const robots = context?.robots || [];
  const chosen = robots.filter(robot => ids.includes(robot.id));
  const result = [{label: 'Report position', prompt: commandMode ? 'observe' : 'Observe and report your current estimated position'}];
  if (!chosen.length) return result;
  const landmark = context.landmarks?.[0];
  if (landmark && chosen.filter(robot => robot.kind === 'drone').length <= 1) result.push({label: `Visit ${landmark.label || landmark.id}`, prompt: `Go to ${commandMode ? landmark.id : landmark.label || landmark.id}${commandMode ? '' : '.'}`});
  if (chosen.length === 1 && chosen[0].kind === 'drone') result.push({label: 'Take off & land', prompt: commandMode ? 'take off' : 'Take off, hold briefly, then return and land.'});
  const peer = robots.find(robot => !ids.includes(robot.id));
  if (peer && chosen.every(robot => robot.kind === 'go2')) result.push({label: `Approach ${peer.name}`, prompt: commandMode ? `approach ${peer.id}` : `Approach ${peer.name} and stop at a safe distance.`});
  return result;
}

async function boot() {
  const $ = id => document.getElementById(id);
  const barrier = new ResponseBarrier();
  const selection = new Set(), rows = new Map(), pendingJobs = new Map();
  let state = null, catalog = {max_robots: 6, robots: []}, context = {robots: [], landmarks: []};
  let token = '', planner = {}, kind = '', viewer = null, connected = false;
  let editBusy = false, promptBusy = false, stopBusy = false, stopUnconfirmed = false, pollBusy = false;
  let sceneRevision = null, activitySignature = '', selectionSignature = '', lastReceived = 0;
  let errorEpoch = 0;

  const element = (tag, className, value) => {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (value !== undefined) node.textContent = value;
    return node;
  };
  const human = value => String(value || 'idle').replaceAll('_', ' ');
  const robotName = id => state?.robots?.[id]?.name || id;
  const showError = message => {
    $('action-error').textContent = message || '';
    $('action-error').hidden = !message;
  };
  async function request(path, body) {
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), body ? 20000 : 6000);
    try {
      const response = await fetch(path, {
        method: body === undefined ? 'GET' : 'POST', cache: 'no-store', credentials: 'same-origin', signal: controller.signal,
        headers: body === undefined ? {} : {'Content-Type': 'application/json', 'X-Playground-Token': token},
        ...(body === undefined ? {} : {body: JSON.stringify(body)}),
      });
      const value = await response.json();
      if (!response.ok) throw Error(value.error || `Request failed (${response.status}).`);
      return value;
    } catch (error) {
      if (error.name === 'AbortError') throw Error('The simulator did not respond in time. Check its connection.');
      throw error;
    } finally { clearTimeout(timer); }
  }

  function updateControls() {
    const controls = controlState(state, {selection, connected, token, stopBusy, stopUnconfirmed, editBusy, promptBusy, pendingJobs: [...pendingJobs.values()], maxRobots: catalog.max_robots, prompt: $('prompt').value});
    $('spawn').disabled = !controls.spawn || !kind;
    $('spawn').textContent = editBusy ? 'Updating scene…' : `Add ${kind === 'drone' ? 'drone' : 'Go2'} & reset scene`;
    $('robot-name').disabled = !controls.edit;
    for (const card of $('catalog').querySelectorAll('button')) card.disabled = !controls.edit;
    $('remove').hidden = controls.ids.length !== 1;
    $('remove').disabled = !controls.remove;
    $('reset').disabled = !controls.edit;
    $('send').disabled = !controls.send;
    $('send').textContent = promptBusy ? 'Sending…' : 'Send task ↗';
    $('select-all').disabled = !Object.keys(state?.robots || {}).length;
    $('select-all').textContent = controls.ids.length && controls.ids.length === Object.keys(state.robots).length ? 'Clear selection' : 'Select all';
    $('focus-view').disabled = !controls.ids.length || !viewer;
    $('stop').setAttribute('aria-busy', String(stopBusy));
    $('stop').textContent = stopBusy ? '■ Stopping…' : '■ Stop all';
    $('edit-help').textContent = editBusy ? 'Rebuilding the scene. All robots return to their starting positions.' : !state?.can_edit && state ? 'Wait for tasks to finish and drones to land, or press Stop all.' : 'Adding or removing a robot resets every robot to its starting position.';
  }

  function updateSelection() {
    for (const id of selection) if (!Object.hasOwn(state?.robots || {}, id)) selection.delete(id);
    for (const [id, row] of rows) {
      row.root.classList.toggle('selected', selection.has(id));
      row.input.checked = selection.has(id);
    }
    viewer?.setSelection(selection);
    const ids = [...selection];
    const signature = JSON.stringify([ids, ids.map(robotName), context.scene_revision, planner.mode]);
    if (signature !== selectionSignature) {
      selectionSignature = signature;
      $('selection-count').textContent = ids.length ? `${ids.length} selected` : 'None selected';
      $('recipients').replaceChildren(...(ids.length ? ids.map(id => element('span', 'recipient-chip', robotName(id))) : [element('span', 'empty-recipient', 'Choose at least one robot')]));
      $('suggestions').replaceChildren(...suggestions(context, ids, planner.mode === 'commands').map(value => {
        const button = element('button', 'suggestion', value.label);
        button.type = 'button';
        button.addEventListener('click', () => { $('prompt').value = value.prompt; $('prompt').focus(); updateControls(); });
        return button;
      }));
      const air = ids.some(id => state.robots[id].kind === 'drone');
      $('planner-description').textContent = planner.mode === 'commands' ? 'Direct commands only. Try the examples below.' : 'Describe a task. The planner uses the selected robots and this scene.';
      if (air) $('planner-description').textContent += ' Flights return to launch and land before finishing. One drone can fly at a time.';
    }
    const robot = ids.length === 1 ? state.robots[ids[0]] : null;
    $('selection-section').hidden = !robot;
    if (robot) {
      $('selected-kind').textContent = robot.kind === 'drone' ? 'Air · drone' : 'Ground · Go2';
      const estimate = robot.estimate;
      const valid = connected && estimate?.available === true && Array.isArray(estimate.position_m) && estimate.position_m.length === 3 && estimate.position_m.every(Number.isFinite);
      const details = [
        ['Name', robot.name], ['State', human(robot.mode)],
        ['Localization', valid ? 'Available' : 'Unavailable'],
        ['Estimated position', valid ? `${estimate.position_m.map(n => n.toFixed(2)).join(', ')} m` : connected ? 'Waiting for an observation' : 'No current connection'],
      ];
      if (valid && Number.isFinite(estimate.yaw)) details.push(['Estimated heading', `${Math.round(estimate.yaw * 180 / Math.PI)}°`]);
      if (valid && Number.isFinite(estimate.confidence)) details.push(['Fit score', estimate.confidence.toFixed(2)]);
      $('selection-detail').replaceChildren(...details.map(([label, value]) => {
        const row = element('div', 'detail-row');
        row.append(element('span', '', label), element('strong', !valid && label === 'Localization' ? 'unavailable' : '', value));
        return row;
      }));
    }
    updateControls();
  }

  function select(id, additive = false) {
    if (!additive) selection.clear();
    if (id && Object.hasOwn(state?.robots || {}, id)) {
      if (additive && selection.has(id)) selection.delete(id);
      else selection.add(id);
    }
    updateSelection();
  }

  function renderRoster() {
    const robots = Object.values(state.robots);
    for (const [id, row] of rows) if (!Object.hasOwn(state.robots, id)) { row.root.remove(); rows.delete(id); }
    if (robots.length && !rows.size) $('roster').replaceChildren();
    for (const robot of robots) {
      let row = rows.get(robot.id);
      if (!row) {
        const root = element('label', 'robot-row');
        const input = element('input', 'robot-checkbox');
        input.type = 'checkbox';
        input.addEventListener('change', () => { if (input.checked) selection.add(robot.id); else selection.delete(robot.id); updateSelection(); });
        const main = element('span', 'robot-row-main'), name = element('span', 'robot-name'), meta = element('span', 'robot-meta'), mode = element('span', 'robot-mode');
        main.append(name, meta); root.append(input, main, mode); $('roster').append(root);
        row = {root, input, name, meta, mode}; rows.set(robot.id, row);
      }
      row.name.textContent = robot.name;
      row.input.setAttribute('aria-label', `Select ${robot.name}`);
      row.meta.replaceChildren(element('i', `robot-kind-dot ${robot.kind === 'drone' ? 'drone' : ''}`), document.createTextNode(robot.kind === 'drone' ? 'Drone · air' : 'Go2 · ground'));
      row.mode.textContent = human(robot.mode);
      row.mode.title = human(robot.mode);
    }
    if (!robots.length) $('roster').replaceChildren(element('div', 'empty-small', 'Your robots will appear here.'));
    $('capacity').textContent = `${robots.length} / ${catalog.max_robots}`;
    $('robot-count').textContent = robots.length;
    $('scene-count').textContent = robots.length ? `${robots.length} ${robots.length === 1 ? 'robot' : 'robots'}` : 'No robots yet';
    $('scene-empty').hidden = robots.length > 0 || !viewer;
    updateSelection();
  }

  function renderActivity() {
    const received = state.prompt_jobs || [];
    for (const job of received) pendingJobs.delete(job.id);
    const jobs = [...received, ...pendingJobs.values()].sort((a, b) => b.created_at - a.created_at).slice(0, 60);
    const tasks = new Map((Array.isArray(state.tasks) ? state.tasks : Object.values(state.tasks || {})).map(task => [task.id || task.task_id, task]));
    const signature = JSON.stringify([jobs, [...tasks.values()], Object.values(state.robots).map(robot => [robot.id, robot.name])]);
    if (signature === activitySignature) return;
    activitySignature = signature;
    $('activity-count').textContent = jobs.length ? `${jobs.length} ${jobs.length === 1 ? 'instruction' : 'instructions'}` : '';
    if (!jobs.length) return;
    $('activity').replaceChildren(...jobs.map(job => {
      const card = element('article', 'job'), head = element('div', 'job-head');
      const status = element('span', 'job-status', human(job.status)); status.dataset.state = job.status;
      const time = element('time', 'job-time', new Date(job.created_at * 1000).toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'}));
      time.dateTime = new Date(job.created_at * 1000).toISOString();
      head.append(status, time);
      const message = element('p', 'job-message');
      const messageLabel = job.status === 'answered' ? 'Planner response' : ['failed', 'cancelled'].includes(job.status) ? 'Instruction status' : job.task_ids?.length ? 'Planner proposal' : 'Planner status';
      message.append(element('span', 'job-message-label', messageLabel), document.createTextNode(job.error || job.message || ''));
      card.append(head, element('p', 'job-prompt', job.prompt), element('p', 'job-recipients', job.robot_ids.map(robotName).join(' · ')), message);
      for (const id of job.task_ids || []) {
        const task = tasks.get(id) || job.results?.find(item => (item.id || item.task_id) === id);
        if (task) {
          const item = element('div', 'job-task', `${robotName(task.robot_id)} · ${human(task.action)} · ${human(task.state || task.status)}${task.phase ? ` · ${human(task.phase)}` : ''}${task.error ? `: ${task.error}` : ''}`);
          const receipts = taskReceipts(task);
          if (receipts.length) {
            const result = element('p', 'task-result');
            result.append(element('span', 'job-message-label', 'Task result'), document.createTextNode(receipts.join(' ')));
            item.append(result);
          }
          card.append(item);
        }
      }
      return card;
    }));
  }

  function setConnection(value) {
    const changed = connected !== value;
    connected = value;
    $('connection').className = `connection ${value ? 'live' : 'offline'}`;
    $('connection').replaceChildren(element('i'), document.createTextNode(value ? 'Live simulation' : 'Disconnected'));
    $('connection-banner').hidden = value;
    if (changed) updateSelection(); else updateControls();
  }

  async function poll() {
    if (pollBusy || editBusy || stopBusy || !token) return;
    pollBusy = true;
    const version = barrier.capture();
    try {
      const next = await request('/api/state');
      if (!barrier.accepts(version)) return;
      if (!next || typeof next.generation !== 'string' || typeof next.robots !== 'object' || !next.robots) throw Error('Invalid simulator state.');
      if (next.scene_revision !== sceneRevision) {
        const [scene, currentContext] = await Promise.all([request('/api/scene'), request('/api/context')]);
        if (!barrier.accepts(version) || scene.scene_revision !== next.scene_revision || currentContext.scene_revision !== next.scene_revision) return;
        context = currentContext;
        if (viewer) {
          try { viewer.loadScene(scene); }
          catch (error) { $('view-message').textContent = error.message; $('view-message').hidden = false; }
        }
        sceneRevision = next.scene_revision;
      }
      if (!barrier.accepts(version)) return;
      state = next;
      planner = next.planner || planner;
      lastReceived = performance.now();
      setConnection(true);
      $('planner-badge').textContent = planner.mode === 'commands' ? 'Direct commands' : 'AI planner';
      $('planner-badge').title = planner.model || 'Built-in command grammar; no language model.';
      try { viewer?.apply(state); } catch (error) { $('view-message').textContent = error.message; $('view-message').hidden = false; }
      $('sim-time').textContent = `${Number.isFinite(state.time) ? state.time.toFixed(1) : '0.0'} s`;
      $('sim-mode').textContent = human(state.mode);
      renderRoster(); renderActivity();
    } catch (error) {
      if (barrier.accepts(version)) { setConnection(false); $('connection-banner').textContent = `${error.message} Displayed poses may be stale.`; }
    } finally { pollBusy = false; }
  }

  async function edit(path, body) {
    if (editBusy || !controlState(state, {selection, connected, token, stopBusy, stopUnconfirmed, editBusy, promptBusy, pendingJobs: [...pendingJobs.values()], maxRobots: catalog.max_robots, prompt: ''}).edit) return;
    editBusy = true; barrier.invalidate();
    const version = barrier.capture(), errorVersion = ++errorEpoch;
    showError(''); updateControls();
    try {
      const result = await request(path, body);
      if (!barrier.accepts(version)) return;
      if (path === '/api/robots') {
        const id = result.id || result.robot_id;
        if (id) { selection.clear(); selection.add(id); }
        $('robot-name').value = '';
      }
    } catch (error) { if (barrier.accepts(version) && errorVersion === errorEpoch) showError(error.message); }
    finally { editBusy = false; barrier.invalidate(); updateControls(); void poll(); }
  }

  $('spawn').addEventListener('click', () => {
    if ($('spawn').disabled) return;
    const name = $('robot-name').value.trim() || defaultName(kind, state.robots);
    void edit('/api/robots', {kind, name});
  });
  $('remove').addEventListener('click', () => { if (!$('remove').disabled && selection.size === 1) void edit('/api/robots/remove', {robot_id: [...selection][0]}); });
  $('reset').addEventListener('click', () => { if (!$('reset').disabled) void edit('/api/reset', {}); });
  $('select-all').addEventListener('click', () => {
    const ids = Object.keys(state?.robots || {}), all = ids.length === selection.size;
    selection.clear(); if (!all) ids.forEach(id => selection.add(id)); updateSelection();
  });
  $('focus-view').addEventListener('click', () => viewer?.focus(selection));
  $('reset-view').addEventListener('click', () => viewer?.overview());
  $('prompt').addEventListener('input', updateControls);
  $('prompt').addEventListener('keydown', event => { if (event.key === 'Enter' && (event.metaKey || event.ctrlKey)) { event.preventDefault(); $('prompt-form').requestSubmit(); } });
  $('prompt-form').addEventListener('submit', async event => {
    event.preventDefault();
    if ($('send').disabled) return;
    const prompt = $('prompt').value.trim(), version = barrier.capture(), errorVersion = ++errorEpoch;
    const payload = {prompt, robot_ids: [...selection], request_id: crypto.randomUUID(), generation: state.generation};
    promptBusy = true; showError(''); updateControls();
    try {
      const job = await request('/api/prompt', payload);
      if (!barrier.accepts(version)) return;
      pendingJobs.set(job.id, job);
      if ($('prompt').value.trim() === prompt) $('prompt').value = '';
      renderActivity();
    } catch (error) { if (barrier.accepts(version) && errorVersion === errorEpoch) showError(error.message); }
    finally { promptBusy = false; updateControls(); void poll(); }
  });
  $('stop').addEventListener('click', async () => {
    if (stopBusy) return;
    if (!token) { showError('The simulator is not connected. Stop could not be sent.'); return; }
    stopBusy = true; barrier.invalidate(); ++errorEpoch; pendingJobs.clear(); setConnection(false);
    showError(''); updateControls();
    try {
      await request('/api/stop', {});
      stopUnconfirmed = false;
    } catch (error) {
      stopUnconfirmed = true;
      showError(`Stop was not confirmed. ${error.message} Press Stop all again.`);
    } finally { stopBusy = false; barrier.invalidate(); updateControls(); void poll(); }
  });

  try {
    const module = await import('/viewer.js');
    viewer = new module.PlaygroundViewer($('scene'), $('view-message'), $('robot-labels'), select);
  } catch (error) { $('view-message').textContent = error.message; $('view-message').hidden = false; }

  async function connect() {
    try {
      const [config, types] = await Promise.all([request('/api/config'), request('/api/catalog')]);
      token = config.csrf_token; planner = config.planner; catalog = types; kind = types.robots[0]?.kind || '';
      $('catalog').replaceChildren(...catalog.robots.map(robot => {
        const card = element('button', 'catalog-card');
        card.type = 'button'; card.dataset.kind = robot.kind; card.title = robot.description;
        card.setAttribute('aria-pressed', String(kind === robot.kind));
        card.append(element('span', 'catalog-icon', robot.kind === 'drone' ? 'AIR' : 'GO2'), element('span', 'catalog-label', robot.label), element('span', 'catalog-type', robot.kind === 'drone' ? 'Air scout' : 'Ground explorer'));
        card.addEventListener('click', () => {
          kind = robot.kind;
          for (const button of $('catalog').querySelectorAll('button')) button.setAttribute('aria-pressed', String(button.dataset.kind === kind));
          updateControls();
        });
        return card;
      }));
      await poll();
    } catch (error) {
      setConnection(false); showError(error.message);
      setTimeout(connect, 2500);
    }
  }
  // Safari can suspend timers and animation frames while the tab is inactive.
  // Resume only reads and painting; focus never repeats an instruction.
  function refreshVisible() {
    if (document.visibilityState === 'hidden') return;
    if (lastReceived && performance.now() - lastReceived > 3000) setConnection(false);
    viewer?.resize();
    void poll();
  }
  document.addEventListener('visibilitychange', refreshVisible);
  window.addEventListener('focus', refreshVisible);
  window.addEventListener('pageshow', refreshVisible);
  await connect();
  setInterval(() => { if (lastReceived && performance.now() - lastReceived > 3000 && connected) setConnection(false); void poll(); }, 180);
}

if (typeof document !== 'undefined') boot().catch(error => {
  const alert = document.getElementById('action-error');
  alert.textContent = error.message; alert.hidden = false;
});
