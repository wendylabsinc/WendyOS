export type RobotTask = {
  destination?: string;
  query?: string;
  barks?: number;
  evidence_id?: string;
  camera_target?: string;
  doorway?: { line_up: string; through: string };
  return?: boolean;
};
export type RobotSnapshot = {
  Frame: string;
  Ready: boolean;
  Aligned: boolean;
  Moving: boolean;
  Message: string;
  X: number;
  Z: number;
};
export type TaskRun = {
  id: string;
  state: string;
  step: number;
  tasks: RobotTask[];
  lease_ms: number;
  events: {
    at_unix_ms: number;
    step: number;
    state: string;
    message: string;
    snapshot: RobotSnapshot;
  }[];
};
type Transport = (body: Record<string, unknown>) => Promise<TaskRun>;

// Only an explicit start arms renewal. A delayed response, reconnect, status
// inspection, or return to a visible tab cannot restart a stopped run.
export class TaskSupervisor {
  private active = false;
  private id = "";
  private timer: ReturnType<typeof setTimeout> | undefined;
  private closed = false;
  constructor(
    private send: Transport,
    private update: (run: TaskRun) => void,
    private failed: (error: unknown) => void,
  ) {}
  async start(tasks: RobotTask[], id: string) {
    if (this.closed || this.active)
      throw new Error("This task session is unavailable.");
    this.id = id;
    this.active = true;
    try {
      const run = await this.send({
        operation: "start",
        id,
        tasks,
        area_clear: true,
      });
      if (!this.active || this.closed || id !== this.id) {
        await this.send({ operation: "stop", id });
        return;
      }
      this.receive(run);
    } catch (error) {
      if (id === this.id) {
        this.stop();
        if (!this.closed) this.failed(error);
      }
    }
  }
  private receive(run: TaskRun) {
    if (!this.active || this.closed || run.id !== this.id) return;
    this.update(run);
    if (run.state !== "running") {
      this.active = false;
      return;
    }
    this.timer = setTimeout(() => {
      void this.renew();
    }, 500);
  }
  private async renew() {
    if (!this.active || this.closed) return;
    const id = this.id;
    try {
      this.receive(await this.send({ operation: "renew", id }));
    } catch (error) {
      if (id === this.id) {
        this.stop();
        if (!this.closed) this.failed(error);
      }
    }
  }
  stop() {
    this.active = false;
    clearTimeout(this.timer);
    const id = this.id;
    if (id)
      void this.send({ operation: "stop", id })
        .then((run) => {
          if (!this.closed && id === this.id) this.update(run);
        })
        .catch(() => {});
  }
  close() {
    this.closed = true;
    this.stop();
  }
}
