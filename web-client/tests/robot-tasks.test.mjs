import test from "node:test";
import assert from "node:assert/strict";
import ts from "typescript";
import { readFile } from "node:fs/promises";
const code = ts.transpileModule(
  await readFile(new URL("../lib/robot-tasks.ts", import.meta.url), "utf8"),
  {
    compilerOptions: {
      module: ts.ModuleKind.ESNext,
      target: ts.ScriptTarget.ES2022,
    },
  },
).outputText;
const { TaskSupervisor } = await import(
  `data:text/javascript;base64,${Buffer.from(code).toString("base64")}`
);
const flush = () => new Promise(queueMicrotask);
const status = (id, state = "running") => ({
  id,
  state,
  tasks: [],
  events: [],
  step: 0,
});

test("closing during Start stops the late accepted task without renewing", async () => {
  let accept;
  const calls = [];
  const control = new TaskSupervisor(
    async (body) => {
      calls.push(body.operation);
      if (body.operation === "start")
        return new Promise((resolve) => {
          accept = resolve;
        });
      return status(body.id, "canceled");
    },
    () => assert.fail("updated closed UI"),
    assert.fail,
  );
  const starting = control.start([{ return: true }], "run-one");
  control.close();
  accept(status("run-one"));
  await starting;
  assert.deepEqual(calls, ["start", "stop", "stop"]);
});
test("renewal failure stops and cannot rearm on a delayed response", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const calls = [];
  let failure;
  const control = new TaskSupervisor(
    async (body) => {
      calls.push(body.operation);
      if (body.operation === "renew") throw new Error("offline");
      return status(
        body.id,
        body.operation === "stop" ? "canceled" : "running",
      );
    },
    () => {},
    (e) => {
      failure = e;
    },
  );
  await control.start([{ return: true }], "run-one");
  t.mock.timers.tick(500);
  await flush();
  await flush();
  assert.match(String(failure), /offline/);
  t.mock.timers.tick(10000);
  await flush();
  assert.deepEqual(calls, ["start", "renew", "stop"]);
  control.close();
});
test("Stop while a renewal is in flight ignores its running result", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const calls = [];
  let renew;
  const control = new TaskSupervisor(
    async (body) => {
      calls.push(body.operation);
      if (body.operation === "renew")
        return new Promise((resolve) => {
          renew = resolve;
        });
      return status(
        body.id,
        body.operation === "stop" ? "canceled" : "running",
      );
    },
    () => {},
    assert.fail,
  );
  await control.start([{ return: true }], "run-one");
  t.mock.timers.tick(500);
  control.stop();
  renew(status("run-one"));
  await flush();
  t.mock.timers.tick(10000);
  await flush();
  assert.deepEqual(calls, ["start", "renew", "stop"]);
  control.close();
});
