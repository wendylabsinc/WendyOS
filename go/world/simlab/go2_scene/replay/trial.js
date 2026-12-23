// A replay file supplies numeric states only. Geometry and camera definitions
// always come from the compiled inspection scene embedded in this viewer.
const actions = new Set([
  'forward',
  'backward',
  'strafe_left',
  'strafe_right',
  'turn_left',
  'turn_right',
  'stop'
])
export function validateTrial(trial, scene) {
  if (trial?.schema !== 'wendy.mujoco.teleop-replay.v1')
    throw Error('Choose a SimLab teleoperation trial.json file.')
  if (trial.scene_sha256 !== scene.sourceHash)
    throw Error('This trial was recorded in a different MuJoCo scene.')
  if (
    !Array.isArray(trial.bodies) ||
    trial.bodies.length !== scene.bodies.length ||
    !trial.bodies.every((name, i) => name === scene.bodies[i])
  )
    throw Error('The trial uses a different robot or body order.')
  if (
    trial.sample_hz !== 25 ||
    !Array.isArray(trial.frames) ||
    trial.frames.length < 2 ||
    trial.frames.length > 601
  )
    throw Error('Expected 2 to 601 poses sampled at 25 Hz.')
  for (let i = 0; i < trial.frames.length; i++) {
    const frame = trial.frames[i]
    if (
      !Number.isFinite(frame?.t) ||
      Math.abs(frame.t - i / 25) > 1e-5 ||
      !Array.isArray(frame.poses) ||
      frame.poses.length !== scene.bodies.length
    )
      throw Error('Missing or misordered frame ' + i + '.')
    for (const pose of frame.poses) {
      if (
        !Array.isArray(pose) ||
        pose.length !== 7 ||
        !pose.every(Number.isFinite) ||
        Math.abs(Math.hypot(...pose.slice(3)) - 1) > 0.002
      )
        throw Error('Invalid rigid body pose at frame ' + i + '.')
    }
  }
  const duration = trial.frames.at(-1).t
  if (!Array.isArray(trial.actions) || !trial.actions.length || trial.actions.length > 12)
    throw Error('Missing or invalid model actions.')
  let previousEnd = 0
  for (const step of trial.actions) {
    if (
      !actions.has(step?.action) ||
      !Number.isFinite(step.start_s) ||
      !Number.isFinite(step.end_s) ||
      step.start_s < previousEnd - 1e-6 ||
      step.start_s < 0 ||
      step.end_s <= step.start_s ||
      step.start_s > duration ||
      step.end_s > duration + 0.04001
    )
      throw Error('Invalid action interval in the model trace.')
    previousEnd = step.end_s
  }
  return trial
}
