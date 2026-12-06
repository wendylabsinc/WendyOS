"use client";
import { useEffect, useRef, useState } from "react";
import Image from "next/image";
import { Button } from "@/components/ui/button";
import { WendyClient } from "@/lib/client";
import {
  TaskSupervisor,
  type RobotTask,
  type TaskRun,
} from "@/lib/robot-tasks";

type State = {
  configured: boolean;
  ready: boolean;
  reason: string;
  doorway: boolean;
};
type Camera = { source: string; description: string; available: boolean };
type View = { view: string; jpeg: string; width: number; height: number };
type Floor = {
  green_rows: [number, number, number][];
  red_rows: [number, number, number][];
  cell_m: number;
};

export default function G1Controls({
  client,
  frame,
  destinations,
}: {
  client: WendyClient;
  frame: string;
  destinations: string[];
}) {
  const [state, setState] = useState<State | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [destination, setDestination] = useState("");
  const [target, setTarget] = useState<RobotTask | null>(null);
  const [kind, setKind] = useState("walk");
  const [drink, setDrink] = useState("current");
  const [arm, setArm] = useState("left");
  const [clear, setClear] = useState(false);
  const [run, setRun] = useState<TaskRun | null>(null);
  const [cameras, setCameras] = useState<Camera[]>([]);
  const [source, setSource] = useState("");
  const [view, setView] = useState<View | null>(null);
  const [floor, setFloor] = useState<Floor | null>(null);
  const alive = useRef(false);
  const supervisor = useRef<TaskSupervisor | null>(null);
  const settings = useRef({ kind, drink, arm });
  useEffect(() => {
    settings.current = { kind, drink, arm };
  }, [kind, drink, arm]);
  const active = run?.state === "running";
  const send = <T,>(body: unknown) =>
    client.call<T>("robot-twin", { path: "/v1/g1-task", body });
  const camera = <T,>(body: Record<string, unknown>) =>
    client.call<T>("robot-twin", {
      path: "/v1/robot/camera-target",
      body: { ...body, frame, handle: "g1" },
    });

  useEffect(() => {
    alive.current = true;
    let timer: ReturnType<typeof setTimeout>;
    const control = new TaskSupervisor(
      (body) =>
        client.call<TaskRun>("robot-twin", {
          path: "/v1/g1-task",
          body: {
            ...body,
            frame,
            ...(body.operation === "start" ? settings.current : {}),
          },
        }),
      (r) => {
        if (alive.current) setRun(r);
      },
      (e) => {
        if (alive.current) {
          setError(String(e));
          setRun((r) => (r ? { ...r, state: "failed" } : null));
        }
      },
    );
    supervisor.current = control;
    const stop = () => {
      control.stop();
      setClear(false);
    };
    const hidden = () => {
      if (document.visibilityState !== "visible") stop();
    };
    document.addEventListener("visibilitychange", hidden);
    window.addEventListener("pagehide", stop);
    async function poll() {
      try {
        const result = await client.call<State>("robot-twin", {
          path: "/v1/g1-task",
          body: { operation: "inspect", frame },
        });
        if (alive.current) setState(result);
      } catch (e) {
        control.stop();
        if (alive.current) setError(String(e));
      }
      if (alive.current) timer = setTimeout(poll, 2000);
    }
    void poll();
    client
      .call<{ sources: Camera[] }>("robot-twin", {
        path: "/v1/robot/camera-target",
        body: { operation: "sources", frame, handle: "g1" },
      })
      .then((result) => {
        if (alive.current) setCameras(result.sources || []);
      })
      .catch(() => {});
    return () => {
      alive.current = false;
      clearTimeout(timer);
      control.close();
      document.removeEventListener("visibilitychange", hidden);
      window.removeEventListener("pagehide", stop);
    };
  }, [client, frame]);
  async function act(work: () => Promise<void>) {
    setBusy(true);
    setError("");
    try {
      await work();
    } catch (e) {
      if (alive.current) setError(String(e));
    } finally {
      if (alive.current) setBusy(false);
    }
  }
  const tasks: RobotTask[] = target
    ? [target]
    : destination.trim()
      ? [{ destination: destination.trim() }]
      : [];
  const spans = floor ? [...floor.green_rows, ...floor.red_rows] : [];
  const bounds = spans.reduce(
    (b, r) => [
      Math.min(b[0], r[0]),
      Math.min(b[1], r[1]),
      Math.max(b[2], r[2]),
      Math.max(b[3], r[1] + (floor?.cell_m || 0)),
    ],
    [Infinity, Infinity, -Infinity, -Infinity],
  );

  return (
    <div className="space-y-4" aria-label="G1 controls">
      <p role="status">
        {state?.ready ? "G1 ready" : state?.reason || "Checking G1"}
      </p>
      {error && (
        <p className="inline-error" role="alert">
          {error}
        </p>
      )}
      <div className="flex gap-2">
        <Button
          variant="destructive"
          onClick={() => {
            supervisor.current?.stop();
            setClear(false);
            void act(async () =>
              setRun(
                await send<TaskRun>({
                  operation: "stop",
                  id: run?.id === "pending" ? "" : run?.id || "",
                }),
              ),
            );
          }}
        >
          Stop navigation
        </Button>
        <Button
          variant="outline"
          disabled={busy || active}
          onClick={() =>
            void act(async () => {
              const result = await send<{
                status?: string;
                accepted?: boolean;
                error?: string;
              }>({ operation: "recover", frame });
              if (result.accepted === false)
                throw new Error(
                  result.error ||
                    result.status ||
                    "Position could not be verified",
                );
              setError(result.status || "Position recovery finished");
            })
          }
        >
          Recover room position
        </Button>
      </div>
      <div className="space-y-2">
        <Button
          variant="outline"
          disabled={busy || active}
          onClick={() =>
            void act(async () =>
              setFloor(await send<Floor>({ operation: "floor", frame })),
            )
          }
        >
          Show floor and exclusions
        </Button>
        {floor && spans.length > 0 && (
          <>
            <p className="subtle">
              Green marks destinations on clear room floor. Red marks
              exclusions. Select green floor to preview a destination.
            </p>
            <svg
              role="img"
              aria-label="G1 floor plan with clear floor and exclusions"
              className="w-full max-w-2xl max-h-80"
              viewBox={`${bounds[0]} ${bounds[1]} ${bounds[2] - bounds[0]} ${bounds[3] - bounds[1]}`}
            >
              {floor.green_rows.map((r, i) => (
                <rect
                  key={`g${i}`}
                  x={r[0]}
                  y={r[1]}
                  width={r[2] - r[0]}
                  height={floor.cell_m}
                  fill="#198754"
                  onClick={
                    active || busy
                      ? undefined
                      : (event) => {
                          const matrix =
                            event.currentTarget.ownerSVGElement?.getScreenCTM();
                          if (!matrix) return;
                          const point = new DOMPoint(
                            event.clientX,
                            event.clientY,
                          ).matrixTransform(matrix.inverse());
                          void act(async () => {
                            const result = await send<{
                              camera_target: string;
                            }>({
                              operation: "floor-target",
                              frame,
                              x: point.x,
                              z: -point.y,
                            });
                            setTarget({ camera_target: result.camera_target });
                            setClear(false);
                          });
                        }
                  }
                />
              ))}
              {floor.red_rows.map((r, i) => (
                <rect
                  key={`r${i}`}
                  x={r[0]}
                  y={r[1]}
                  width={r[2] - r[0]}
                  height={floor.cell_m}
                  fill="#c73636"
                />
              ))}
            </svg>
          </>
        )}
      </div>
      <p className="subtle">
        Position recovery compares LiDAR and configured room cameras while the
        G1 remains stationary.
      </p>
      {kind === "fetch" && (
        <p className="subtle">
          Fetch approaches the destination and starts the installed pickup
          skill. After handoff, use the pickup controller to monitor or stop the
          arm.
        </p>
      )}
      <div className="flex flex-wrap gap-3">
        <label>
          Task{" "}
          <select
            value={kind}
            disabled={active}
            onChange={(e) => {
              setKind(e.target.value);
              setClear(false);
            }}
          >
            <option value="walk">Walk to destination</option>
            <option value="fetch">Approach and fetch drink</option>
          </select>
        </label>
        <label>
          Destination{" "}
          <input
            list="g1-destinations"
            value={destination}
            disabled={active}
            onChange={(e) => {
              setDestination(e.target.value);
              setTarget(null);
              setClear(false);
            }}
            placeholder="Saved place"
          />
        </label>
        <datalist id="g1-destinations">
          {destinations.map((name) => (
            <option key={name}>{name}</option>
          ))}
        </datalist>
        {kind === "fetch" && (
          <>
            <label>
              Drink{" "}
              <input
                value={drink}
                pattern="[a-z0-9_-]{1,30}"
                maxLength={30}
                disabled={active}
                onChange={(e) => {
                  setDrink(e.target.value);
                  setClear(false);
                }}
              />
            </label>
            <label>
              Arm{" "}
              <select
                value={arm}
                disabled={active}
                onChange={(e) => {
                  setArm(e.target.value);
                  setClear(false);
                }}
              >
                <option value="left">Left</option>
                <option value="right">Right</option>
              </select>
            </label>
          </>
        )}
      </div>
      {cameras.length > 0 && (
        <div className="space-y-2">
          <label>
            Room camera{" "}
            <select
              value={source}
              disabled={active}
              onChange={(e) => {
                setSource(e.target.value);
                setView(null);
              }}
            >
              <option value="">Choose a camera</option>
              {cameras
                .filter((c) => c.available)
                .map((c) => (
                  <option key={c.source} value={c.source}>
                    {c.description || c.source}
                  </option>
                ))}
            </select>
          </label>
          <Button
            variant="outline"
            disabled={!source || busy || active}
            onClick={() =>
              void act(async () =>
                setView(await camera<View>({ operation: "snapshot", source })),
              )
            }
          >
            Refresh camera
          </Button>
          {view && (
            <button
              className="block max-w-2xl"
              aria-label="Choose G1 floor destination"
              disabled={active || busy}
              onClick={(event) => {
                const rect = event.currentTarget.getBoundingClientRect();
                const u =
                    ((event.clientX - rect.left) * view.width) / rect.width,
                  v = ((event.clientY - rect.top) * view.height) / rect.height;
                void act(async () => {
                  const result = await camera<{ camera_target: string }>({
                    operation: "target",
                    view: view.view,
                    u,
                    v,
                  });
                  setTarget({ camera_target: result.camera_target });
                  setClear(false);
                });
              }}
            >
              <Image
                unoptimized
                src={`data:image/jpeg;base64,${view.jpeg}`}
                width={view.width}
                height={view.height}
                className="w-full h-auto"
                alt="Room camera. Select measured floor for the G1 destination."
              />
            </button>
          )}
        </div>
      )}
      {target && (
        <p>
          Floor destination selected. Start within 30 seconds or refresh it.
        </p>
      )}
      <label className="flex gap-2">
        <input
          type="checkbox"
          checked={clear}
          disabled={active}
          onChange={(e) => setClear(e.target.checked)}
        />
        I am attending the G1 and the route and work area are clear.
      </label>
      <Button
        disabled={
          busy || active || !clear || !state?.ready || tasks.length !== 1
        }
        onClick={() => {
          if (document.visibilityState !== "visible") return;
          setClear(false);
          setRun({
            id: "pending",
            state: "running",
            step: 0,
            tasks,
            events: [],
            lease_ms: 0,
          });
          void supervisor.current?.start(tasks, crypto.randomUUID());
        }}
      >
        Start G1 task
      </Button>
      {run && (
        <div>
          <h3>Task inspector</h3>
          <p role="status">{run.state}</p>
          <ol>
            {run.events.map((event, i) => (
              <li key={i}>
                {new Date(event.at_unix_ms).toLocaleTimeString()} ·{" "}
                {event.message}
              </li>
            ))}
          </ol>
        </div>
      )}
    </div>
  );
}
