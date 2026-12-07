const $ = id => document.getElementById(id);
let state, houseView, polling = false, siteData = null, siteRequested = false;
import('./scene.js').then(({createHouseView}) => {
  houseView = createHouseView($('house-view'), $('scene-labels'), $('scene-message'));
  if (siteData) houseView.setSite(siteData);
  if (state) houseView.update(state);
}).catch(error => {
  console.error('House 3D view:', error);
  $('scene-message').hidden = false;
  $('scene-message').textContent = '3D view unavailable. Enable WebGL 2 in your browser and reload. House controls are still available.';
});
const names={living_room:'Living room',kitchen:'Kitchen',bedroom:'Bedroom',kitchen_pickup:'Kitchen',living_room_dropoff:'Living room',helper:'With helper'};
async function request(path,body={}){const response=await fetch(path,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});const result=await response.json();if(!response.ok)throw Error(result.error||'Request failed');return result;}
function showError(error){$('answer').textContent=error.message;}
function showEnvironment() {
  const site = siteData && $('scene-source').value === 'site';
  houseView?.setSiteMode(Boolean(site));
  $('scene-title').textContent = site ? siteData.display_name + ' · 3D scan' : 'Synthetic house demo';
  $('page-title').textContent = site ? siteData.display_name : 'What needs doing?';
  $('page-intro').textContent = site ? (state?.vision?.live ? 'Your room scan, with localization from the live camera.' : 'Your room scan, with rendered camera-localization tests.') : 'Give Wendy a task. Watch the simulated house respond.';
  $('scene-caption').textContent = site ? (state?.vision?.live ? 'Imported scan · Live camera' : 'Imported scan · Rendered test views') : 'Live simulation';
  $('demo-metrics').hidden = Boolean(site);
  $('demo-suggestions').hidden = Boolean(site);
  $('site-suggestions').hidden = !site;
  $('reset').hidden = Boolean(site);
  $('prompt').placeholder = site ? 'Describe this room scan and check the camera-localization results.' : 'Give the simulated house a task.';
  $('world-note').textContent = site ? `${siteData.preview.reference_landmarks.toLocaleString()} visual landmarks from ${siteData.preview.reference_frames} reference frames. ${state?.vision?.live ? 'Live camera connected; its position is not yet verified.' : 'No live cameras connected.'} No physical robots connected. Scanned appliances are geometry only.` : 'Simulated sensors and a known floor plan. Grasping and cleaning use task models. No physical robots are connected.';
}
$('scene-source').onchange = showEnvironment;
async function loadSite() {
  if (siteRequested) return;
  siteRequested = true;
  try {
    const response = await fetch('/api/site', {cache:'no-store'});
    if (!response.ok) throw Error('Scan unavailable');
    siteData = (await response.json()).site;
    if (!siteData) { siteRequested = false; return; }
    houseView?.setSite(siteData);
    $('scene-source').hidden = false;
    showEnvironment();
  } catch (error) { siteRequested = false; }
}
$('request-form').addEventListener('submit',async e=>{e.preventDefault();$('send').disabled=true;try{await request('/api/request',{prompt:$('prompt').value});await poll();}catch(e){showError(e);$('send').disabled=false;}});
$('stop').onclick=async()=>{try{await request('/api/stop');await poll();}catch(e){showError(e)}};
$('reset').onclick=async()=>{try{await request('/api/reset');await poll();}catch(e){showError(e)}};
document.querySelectorAll('[data-prompt]').forEach(button=>button.onclick=()=>{$('prompt').value=button.dataset.prompt;$('prompt').focus()});
async function poll(){if(polling)return;polling=true;try{const response=await fetch('/api/state',{cache:'no-store'});const next=await response.json();if(!response.ok)throw Error(next.error||'House unavailable');state=next;houseView?.update(state);showEnvironment();$('connection').textContent=next.vision?.live?'Connected · Live camera + room scan':next.vision?.site?'Connected · Imported scan + rendered tests':'Connected · Simulation';$('temperature').textContent=state.sensors.living_room_temperature_c.toFixed(1)+'°C';$('ac').textContent=state.appliances.air_conditioner.on?'Cooling to '+state.appliances.air_conditioner.target_c+'°C':'AC off';$('solar').textContent=(state.sensors.solar_watts/1000).toFixed(1)+' kW';$('surplus').textContent=((state.sensors.solar_watts-state.sensors.house_load_watts)/1000).toFixed(1)+' kW surplus';$('cup').textContent=names[state.cup.location]||state.cup.location;$('sim-time').textContent=Math.floor(state.simulation_seconds)+' s';$('model').textContent=state.model+' · '+state.transport;$('recording').textContent=state.recording.error?'Recording needs attention: '+state.recording.error:state.recording.acknowledged.toLocaleString()+' records acknowledged · '+(state.recording.agent_socket?'Wendy Data on device':'Local Wendy Data');const turn=state.request;$('task-state').textContent=({idle:'Ready',working:'Working',completed:'Done',failed:'Needs attention',canceled:'Stopped'})[turn.state]||turn.state;$('send').disabled=turn.state==='working';$('answer').textContent=turn.error||turn.answer||(turn.state==='working'?'Wendy is working on your request.':'Choose a task to get started.');const events=(state.activity||[]).filter(e=>['request','tool','a2a','error','stop','build','app'].includes(e.kind)).slice(-14).reverse();$('activity').replaceChildren(...events.map(e=>{const li=document.createElement('li'),stamp=document.createElement('span');stamp.textContent=new Date(e.at).toLocaleTimeString()+' · '+(e.tool||e.kind);li.append(stamp,document.createTextNode(activityText(e)));return li}));}catch(e){$('connection').textContent='Connection interrupted';}finally{polling=false;} }
setInterval(poll,500);poll();
let selectedApp='', newestApp='';
const labels={temperature_c:'Room temperature',cup_location:'Cup location',kitchen_clean:'Kitchen clean',living_room_clean:'Living room clean',bedroom_clean:'Bedroom clean',light_on:'Living room light',dishwasher_on:'Dishwasher',trained_model:'Model evaluated',published_app:'App created',deployed_app:'App running'};
function sendAppState(){if(state)$('app-preview').contentWindow?.postMessage({type:'house-state',state:{sensors:state.sensors,appliances:state.appliances,cup:state.cup,dirt:state.dirt,robots:state.robots}},'*');}
$('app-preview').addEventListener('load',sendAppState);
$('app-select').addEventListener('change',()=>{selectedApp=$('app-select').value;$('app-preview').src=selectedApp;});
setInterval(()=>{
  if(!state)return;
  $('checks').replaceChildren(...(state.request.checks||[]).map(check=>{const row=document.createElement('li');row.textContent=(check.met?'✓ ':'○ ')+(labels[check.property]||check.property)+' · '+(typeof check.observed==='boolean'?(check.observed?'yes':'no'):(names[check.observed]||check.observed));row.className=check.met?'met':'unmet';return row;}));
  const apps=state.apps||[];$('generated-apps').hidden=!apps.length;
  if(apps.length){const latest=apps[apps.length-1].preview_url;const options=apps.map(app=>{const option=document.createElement('option');option.value=app.preview_url;option.textContent=app.title;return option;});$('app-select').replaceChildren(...options);if(latest!==newestApp||!apps.some(app=>app.preview_url===selectedApp)){selectedApp=latest;newestApp=latest;$('app-preview').src=selectedApp;}$('app-select').value=selectedApp;sendAppState();}
},500);

function activityText(event) {
  if(event.kind!=='tool')return event.text.slice(0,300);
  let args={};try{args=JSON.parse(event.text)}catch(e){}
  switch(event.tool){
    case 'house_plan': return 'Checking the requested outcomes.';
    case 'house_observe': return 'Reading house sensors and robot positions.';
    case 'house_history': return 'Reading recorded changes and stable intervals.';
    case 'house_learn': return 'Training and evaluating a thermal model.';
    case 'app_create': return 'Writing '+(args.title||'an app')+'.';
    case 'app_deploy': return 'Building and starting the app container.';
    case 'robot_delegate': return (args.robot==='helper'?'Helper':'Vacuum')+': '+(args.action||'task')+' '+(names[args.target]||args.target||'')+'.';
    case 'house_appliance': return 'Adjusting '+(args.name||'appliance').replaceAll('_',' ')+'.';
    default: return event.tool.replaceAll('_',' ');
  }
}

let visionPolling = false;
$('build-references').onclick = async () => {
  try { await request('/api/vision/references/build'); await pollVision(); }
  catch (error) { $('references-status').textContent = error.message; }
};
$('train-camera').onclick = async () => {
  $('train-camera').disabled = true;
  try { await request('/api/vision/train'); await pollVision(); }
  catch (error) { $('training-status').textContent = error.message; $('train-camera').disabled = false; }
};
for (const action of ['start', 'solve', 'cancel']) {
  $('calibration-'+action).onclick = async () => {
    try { await request('/api/vision/calibration/'+action); await pollVision(); }
    catch (error) { $('calibration-status').textContent = error.message; }
  };
}
async function pollVision() {
  if (visionPolling) return;
  visionPolling = true;
  try {
    const response = await fetch('/api/vision', {cache: 'no-store'});
    if (!response.ok) throw Error('Camera service unavailable');
    const vision = await response.json();
    const calibration = vision.calibration;
    const calibrating = ['collecting', 'solving'].includes(calibration?.state);
    if (vision.site && !siteData) loadSite();
    $('vision-status').textContent = vision.error || (calibrating ? 'Localization paused for lens calibration' : ({ready:vision.live ? 'Live camera · ' + (vision.cameras?.some(c=>c.status==='estimated') ? 'Pose estimate' : 'Not localized') : vision.site ? 'Rendered scan views · Camera pose estimates' : 'Live simulated RGB · Camera pose estimates',loading:'Loading camera model…',not_configured:'No camera model configured.'})[vision.status] || vision.status);
    $('vision-scope').textContent = vision.scope + (vision.live ? ' Orange candidates are shown only when you enable them.' : ' Blue markers are model estimates.');
    $('camera-cards').replaceChildren(...(vision.cameras || []).map(camera => {
      const card = document.createElement('article'), title = document.createElement('h3'), image = document.createElement('img'), detail = document.createElement('p');
      title.textContent = camera.id.replace('_camera', '').replaceAll('_', ' ') + (camera.origin === 'live' ? ' · live' : vision.site ? ' · rendered' : ' camera');
      image.alt = title.textContent + ' RGB view';
      const source = vision.images?.[camera.id];
      if (source?.startsWith('data:image/jpeg;base64,')) image.src = source;
      const pose = camera.pose;
      detail.textContent = pose && camera.status === 'estimated' ? `Estimate: ${pose[0].toFixed(2)}, ${pose[1].toFixed(2)} m · ${(pose[2]*180/Math.PI).toFixed(0)}° heading` : (camera.status === 'stale' ? 'Frame stale · position unknown' : camera.reason || 'Uncertain match · position unknown');
      const score = document.createElement('small');
      score.textContent = camera.method === 'lens_calibration' ? 'Localization paused. Choose “Skip calibration and localize” to resume.' : ['learned_real_landmarks_pnp','aliked_lightglue_gaussian_pnp'].includes(camera.method)
        ? `${camera.image_width && camera.image_height ? `${camera.image_width}×${camera.image_height} · ` : ''}${camera.nominal_horizontal_fov_deg ? `${camera.nominal_horizontal_fov_deg}° nominal FOV · ` : ''}${camera.keypoints} image features · ${camera.raw_matches !== undefined ? `${camera.raw_matches} image matches · ${camera.depth_matches} with scan depth · ` : ''}${camera.matches} distinct 3D matches · ${camera.inliers} geometric inliers${camera.reprojection_rms_px ? ' · '+camera.reprojection_rms_px.toFixed(2)+' px validation error' : ''} · ${(camera.latency_ms/1000).toFixed(2)} s on-device`
        : `Model match ${camera.confidence < .001 ? '<0.1' : (camera.confidence*100).toFixed(1)}% · ${camera.latency_ms.toFixed(1)} ms on-device inference`;
      card.append(title, image, detail, score); return card;
    }));
    $('candidate-control').hidden = !vision.live;
    const training = vision.training;
    $('camera-training').hidden = !vision.live;
    $('train-camera').disabled = training?.state === 'running';
    const report = training?.report;
    $('training-status').textContent = training?.error || (training?.state === 'running'
      ? 'Training on this device using real scan landmarks…'
      : report ? `Trained on this device in ${report.elapsed_seconds.toFixed(1)} s. ${report.gaussian_data_used ? `Uses captured RGB from ${report.gaussian_splats.toLocaleString()} Gaussian splats. ` : 'Uses grayscale landmark descriptors. '}Held-out real-landmark matches: ${report.held_out.correct}/${report.held_out.accepted} correct under the scan-distance label (${(report.held_out.precision*100).toFixed(1)}%). Fixed descriptor baseline: ${(report.baseline_held_out.precision*100).toFixed(1)}%. This does not measure live position accuracy.`
      : 'Train a matcher from the real landmarks in this scan. Training and model storage stay on this device.');
    const references=vision.references;
    $('camera-references').hidden=!references;
    $('build-references').disabled=references?.state==='running';
    const referenceReport=references?.report;
    $('references-status').textContent=(references?.message||'')+(referenceReport ? ` ${referenceReport.views} reference views${referenceReport.wall_views !== undefined ? ', including '+referenceReport.wall_views+' wall views' : ''} · ${referenceReport.accepted}/${referenceReport.validation_views ?? referenceReport.rendered_validation.length} rendered tests accepted; ${referenceReport.correct} correct. ${referenceReport.device.toUpperCase()} on this device. These tests do not measure real-camera accuracy.` : '');
    $('reference-preview').hidden=!references?.preview;
    if(references?.preview?.startsWith('data:image/jpeg;base64,'))$('reference-preview').src=references.preview;
    $('camera-calibration').hidden = !calibration;
    $('calibration-start').disabled = calibrating;
    $('calibration-solve').disabled = calibration?.state !== 'collecting' || !calibration?.ready;
    $('calibration-cancel').disabled = calibration?.state !== 'collecting';
    $('calibration-status').textContent = calibration ? `${calibration.views} distinct views${calibration.coverage !== undefined ? ' · '+(100*calibration.coverage).toFixed(0)+'% image coverage' : ''}. ${calibration.message}` : '';
    const quality = vision.evaluation;
    $('vision-quality').textContent = quality ? `Rendered validation only — held-out accepted estimates: ${quality.accepted_correct}/${quality.accepted} within 0.3 m and 10°. Accepted ${(quality.coverage*100).toFixed(0)}% of test views.` : '';
  } catch (error) {
    $('vision-status').textContent = error.message;
    $('camera-cards').replaceChildren();
  } finally { visionPolling = false; }
}
setInterval(pollVision, 2000); pollVision();
