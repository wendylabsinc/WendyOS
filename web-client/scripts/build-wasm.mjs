// Run from web-client, inside the Wendy monorepo.
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync, mkdtempSync, rmSync } from "node:fs";
import { gzipSync } from "node:zlib";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
const site = resolve(fileURLToPath(new URL("..", import.meta.url)));
const root = resolve(site, "..");
const work = mkdtempSync(join(tmpdir(), "wendy-web-"));
try {
  for (const [command, name] of [["wendy-web", "wendy"], ["wendy-web-flash", "wendy-flash"]]) {
    execFileSync(
      "go",
      [
        "build",
        // Reproducible off CI: no build paths or checkout state in the module.
        "-trimpath",
        "-buildvcs=false",
        "-ldflags=-s -w",
        "-o",
        join(work, name + ".wasm"),
        "./go/cmd/" + command,
      ],
      {
        cwd: root,
        env: { ...process.env, GOOS: "js", GOARCH: "wasm", CGO_ENABLED: "0" },
        stdio: "inherit",
      },
    );
    const bytes = gzipSync(readFileSync(join(work, name + ".wasm")), { level: 9 });
    writeFileSync(join(site, "public", name + ".wasm.gz"), bytes);
    console.log(
      `Built ${name}: ${(bytes.length / 1024 / 1024).toFixed(1)} MiB compressed`,
    );
  }
  const goroot = execFileSync("go", ["env", "GOROOT"], {
    cwd: root,
    encoding: "utf8",
  }).trim();
  writeFileSync(
    join(site, "public/wasm_exec.js"),
    readFileSync(join(goroot, "lib/wasm/wasm_exec.js")),
  );
} finally {
  rmSync(work, { recursive: true, force: true });
}
