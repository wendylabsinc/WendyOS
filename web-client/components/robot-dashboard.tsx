"use client";

import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/button";
import { WendyClient } from "@/lib/client";
import { TaskSupervisor, type RobotSnapshot, type RobotTask, type TaskRun } from "@/lib/robot-tasks";

type Room = { site: { id: string; name: string; modelRevision: string }; waypoints?: Record<string, unknown>; recognizedPlaces?: Record<string, unknown> };
type Robot = { serial: string; name: string; connected: boolean };
type Reply = { Handle: string; Snapshot: RobotSnapshot; SearchMessage?: string; NeedsGeometry?: boolean };
type Camera = { source: string; description: string; available: boolean };
type CameraView = { view: string; jpeg: string; width: number; height: number; expires_unix_ms: number };

export default function RobotDashboard({ client }: { client: WendyClient }) {
  const [robots, setRobots] = useState<Robot[]>([]);
  const [rooms, setRooms] = useState<Room[]>([]);
  const [serial, setSerial] = useState("");
  const [frame, setFrame] = useState("");
  const [handle, setHandle] = useState("");
  const [snapshot, setSnapshot] = useState<RobotSnapshot | null>(null);
  const [tasks, setTasks] = useState<RobotTask[]>([]);
  const [destination, setDestination] = useState("");
  const [run, setRun] = useState<TaskRun | null>(null);
  const [clear, setClear] = useState(false);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [cameras, setCameras] = useState<Camera[]>([]);
  const [source, setSource] = useState("");
  const [view, setView] = useState<CameraView | null>(null);
  const supervisor = useRef<TaskSupervisor | null>(null);
  const session = useRef("");
  const sequence = useRef(0);
  const mounted = useRef(false);
  const twin = <T,>(path: string, body?: unknown) => client.call<T>("robot-twin", { path, body });
  const active = run?.state === "running";
  const room = rooms.find((r) => `${r.site.id}/${r.site.modelRevision}` === frame);
  const choices = [...new Set([...Object.keys(room?.waypoints || {}), ...Object.keys(room?.recognizedPlaces || {})])];

  useEffect(() => {
    mounted.current = true;
    Promise.all([client.call<Robot[]>("robot-pairings"), client.call<Room[]>("robot-twin", { path: "/v1/rooms" })]).then(([r, maps]) => {
      if (mounted.current) { setRobots(r); setRooms(maps); }
    }).catch((e) => { if (mounted.current) setError(String(e)); });
    return () => {
      mounted.current = false;
      supervisor.current?.close();
      if (session.current) void client.call("robot-twin", { path: "/v1/robot", body: { Operation: "close", Handle: session.current } }).catch(() => {});
    };
  }, [client]);

  useEffect(() => {
    if (!handle) return;
    let alive = true;
    let timer: ReturnType<typeof setTimeout>;
    const send = (body: Record<string, unknown>) => client.call<TaskRun>("robot-twin", { path: "/v1/robot/tasks", body: { ...body, handle } });
    const control = new TaskSupervisor(send, (r) => { if (alive) setRun(r); }, (e) => { if (alive) { setError(String(e)); setRun((r) => r ? { ...r, state: "failed" } : null); } });
    supervisor.current = control;
    const hidden = () => { if (document.visibilityState !== "visible") { control.stop(); setClear(false); } };
    document.addEventListener("visibilitychange", hidden);
    const leaving = () => control.stop();
    window.addEventListener("pagehide", leaving);
    async function poll() {
      try {
        const reply = await client.call<Reply>("robot-twin", { path: "/v1/robot", body: { Operation: "poll", Handle: handle } });
        if (alive) setSnapshot(reply.Snapshot);
      } catch (e) { control.stop(); if (alive) setError(String(e)); }
      if (alive) timer = setTimeout(poll, 1000);
    }
    void poll();
    return () => { alive = false; clearTimeout(timer); control.close(); document.removeEventListener("visibilitychange", hidden); window.removeEventListener("pagehide", leaving); };
  }, [client, handle]);

  async function act(work: () => Promise<void>) {
    setBusy(true); setError("");
    try { await work(); } catch (e) { if (mounted.current) setError(String(e)); }
    finally { if (mounted.current) setBusy(false); }
  }
  async function open() {
    const reply = await twin<Reply>("/v1/robot", { Operation: "open", Serial: serial, Frame: frame });
    if (!mounted.current) { await twin("/v1/robot", { Operation: "close", Handle: reply.Handle }); return; }
    session.current = reply.Handle; sequence.current = 0;
    setHandle(reply.Handle); setSnapshot(reply.Snapshot); setRun(null);
    const list = await twin<{ sources: Camera[] }>("/v1/robot/camera-target", { operation: "sources", handle: reply.Handle }).catch(() => ({ sources: [] }));
    if (mounted.current) setCameras(list.sources || []);
  }
  function add(task: RobotTask) { setTasks((old) => old.length < 5 ? [...old, task] : old); setClear(false); }
  async function stop() {
    supervisor.current?.stop(); setClear(false);
    await twin("/v1/robot", { Operation: "stop", Handle: handle, Sequence: ++sequence.current });
    if (run && run.id !== "pending") setRun(await twin<TaskRun>("/v1/robot/tasks", { operation: "status", handle, id: run.id }));
  }

  return <section className="panel p-5 space-y-5" aria-label="Robot controls">
    <div className="panel-heading"><h2>Robots</h2><span className="subtle">Stay with the robot while a task runs.</span></div>
    {error && <p className="inline-error" role="alert">{error}</p>}
    <div className="flex flex-wrap gap-3">
      <label>Robot <select aria-label="Robot" value={serial} disabled={!!handle || busy} onChange={(e) => setSerial(e.target.value)}><option value="">Choose a paired robot</option>{robots.map((r) => <option key={r.serial} value={r.serial}>{r.name || r.serial}{r.connected ? "" : " (offline)"}</option>)}</select></label>
      <label>Room <select aria-label="Room" value={frame} disabled={!!handle || busy} onChange={(e) => setFrame(e.target.value)}><option value="">Choose a room</option>{rooms.map((r) => <option key={r.site.id} value={`${r.site.id}/${r.site.modelRevision}`}>{r.site.name}</option>)}</select></label>
      {!handle ? <Button disabled={!serial || !frame || busy} onClick={() => void act(open)}>Open controls</Button> : <Button variant="outline" disabled={busy} onClick={() => void act(async () => { supervisor.current?.close(); await twin("/v1/robot", { Operation: "close", Handle: handle }); session.current = ""; setHandle(""); setSnapshot(null); setTasks([]); setView(null); setClear(false); })}>Release controls</Button>}
    </div>
    {snapshot && <p role="status">{snapshot.Message || (snapshot.Ready && snapshot.Aligned ? "Ready" : "Waiting for a verified room position")}{snapshot.Aligned && ` · ${snapshot.X.toFixed(2)}, ${snapshot.Z.toFixed(2)} m`}</p>}
    {handle && <>
      <div className="flex gap-3">
        <Button variant="destructive" onClick={() => void act(stop)}>Stop</Button>
        <Button variant="outline" disabled={busy || active} onClick={() => void act(async () => { const result = await twin<Reply>("/v1/robot", { Operation: "match-room", Handle: handle, Frame: frame, Sequence: ++sequence.current }); if (result.NeedsGeometry) throw new Error("This room needs localization geometry from a room scan."); })}>Find room position</Button>
      </div>
      <div className="space-y-3">
        <h3>Task queue</h3>
        <div className="flex flex-wrap gap-2">
          <label>Destination <input list="robot-destinations" value={destination} disabled={active} onChange={(e) => setDestination(e.target.value)} placeholder="Saved place" /></label>
          <datalist id="robot-destinations">{choices.map((name) => <option key={name}>{name}</option>)}</datalist>
          <Button variant="outline" disabled={active || !destination.trim() || tasks.length >= 5} onClick={() => { add({ destination: destination.trim() }); setDestination(""); }}>Add destination</Button>
          <Button variant="outline" disabled={active || tasks.length >= 5} onClick={() => add({ return: true })}>Return to start</Button>
        </div>
        <ol className="space-y-2">{tasks.map((task, i) => <li key={i} className="flex gap-3 items-center">{i + 1}. {task.destination || (task.return ? "Return to start" : "Camera destination")}<Button size="sm" variant="ghost" disabled={active} onClick={() => { setTasks((old) => old.filter((_, n) => n !== i)); setClear(false); }}>Remove</Button></li>)}</ol>
        <label className="flex gap-2"><input type="checkbox" checked={clear} disabled={active} onChange={(e) => setClear(e.target.checked)} />I am attending the robot and the route is clear.</label>
        <Button disabled={!clear || !tasks.length || active || busy || !snapshot?.Ready || !snapshot.Aligned} onClick={() => { if (document.visibilityState !== "visible") return; setClear(false); setRun({ id: "pending", state: "running", step: 0, tasks, events: [], lease_ms: 0 }); void supervisor.current?.start(tasks, crypto.randomUUID()); }}>Start tasks</Button>
      </div>
      {cameras.length > 0 && <div className="space-y-3">
        <h3>Camera destination</h3>
        <label>Camera <select value={source} onChange={(e) => { setSource(e.target.value); setView(null); }}><option value="">Choose a room camera</option>{cameras.filter((c) => c.available).map((c) => <option key={c.source} value={c.source}>{c.description || c.source}</option>)}</select></label>
        <Button variant="outline" disabled={!source || busy || active} onClick={() => void act(async () => setView(await twin<CameraView>("/v1/robot/camera-target", { operation: "snapshot", handle, source })))}>Refresh camera</Button>
        <p className="subtle">Click measured floor to add a destination. Previewing a target does not move the robot.</p>
        {view && <button className="block max-w-2xl" aria-label="Choose floor destination in camera image" disabled={active || busy || tasks.length >= 5} onClick={(event) => { const rect = event.currentTarget.getBoundingClientRect(); const u = (event.clientX - rect.left) * view.width / rect.width; const v = (event.clientY - rect.top) * view.height / rect.height; void act(async () => { const target = await twin<{ camera_target: string }>("/v1/robot/camera-target", { operation: "target", handle, view: view.view, u, v }); add({ camera_target: target.camera_target }); }); }}><img src={`data:image/jpeg;base64,${view.jpeg}`} width={view.width} height={view.height} alt="Room camera. Select a visible floor destination." className="w-full h-auto" /></button>}
      </div>}
      {run && <div className="space-y-2"><h3>Task inspector</h3><p role="status">{run.state} · step {Math.min(run.step + 1, run.tasks.length)} of {run.tasks.length}</p><ol>{run.events.map((event, i) => <li key={i} className="text-sm py-1"><time>{new Date(event.at_unix_ms).toLocaleTimeString()}</time> · {event.message}</li>)}</ol><Button variant="outline" disabled={run.id === "pending"} onClick={() => void act(async () => setRun(await twin<TaskRun>("/v1/robot/tasks", { operation: "status", handle, id: run.id })))}>Refresh inspector</Button></div>}
    </>}
  </section>;
}
