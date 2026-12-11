# `wendy init`

Creates a new Wendy project: a [`wendy.json`](/docs/reference/app-configuration), scaffolded source files, and optionally an AI assistant session.

Run it with no arguments for an interactive wizard, or pass flags to script it end to end. Every prompt has a matching flag, so any wizard answer can be supplied up front.

## Usage

```sh
# Interactive wizard
wendy init

# Create ./my-app and scaffold into it
wendy init my-app

# Already inside an empty my-app/ — scaffold here instead of nesting ./my-app/my-app
wendy init --here my-app

# Fully non-interactive
wendy init \
  --app-id my-app \
  --target wendyos \
  --language swift \
  --no-extra-entitlements \
  --assistant skip
```

An `[app-id]` argument (or `--app-id`) always creates a new subdirectory of that name. With neither, the wizard offers to scaffold into the current directory instead. Pass `--here` to scaffold into the current directory directly instead of nesting a subdirectory — with an app ID it still writes that as `wendy.json`'s app ID; without one, it infers the app ID from the current directory's name.

With a template, the destination must be a new or empty directory by default, including when using `--here`. A populated directory is rejected before scaffolding, even if it has no `wendy.json`. Use `--force` with `--template` to deliberately overlay an existing directory: template output files, including `wendy.json`, are replaced; unrelated files are retained. Scripts relying on the old implicit overlay behavior must add `--force`. Without it, files arriving during template download or prompts remain protected. A later failure can leave files already written; initialization does not provide whole-project rollback.

## What it produces

1. Picks a **deployment group** within the Linux, Mac, or Microcontrollers tab. A concrete `--template <name>` resolves first instead: when the template supports exactly one target, the question is skipped and the target is inferred with a notice; when it supports several, the picker is narrowed to those.
2. Shows the **projects** for that deployment group. Select a project template (`--template`), or choose **No template** to continue with manual setup.
3. Picks the **language**. Skipped with a notice when the chosen template offers exactly one language.
4. Collects **entitlements** — the capabilities the app needs. See [Entitlements](/docs/reference/app-configuration#entitlements-1).
5. Collects **framework** configuration — currently ROS 2. See [Frameworks](#frameworks).
6. Writes `wendy.json` and scaffolds the project files, plus an `AGENTS.md` that gives coding agents the project's `wendy` commands and a docs index, and a `CLAUDE.md` containing `@AGENTS.md` so Claude Code loads it too. Neither replaces an existing file, and `CLAUDE.md` is only written alongside a new `AGENTS.md`.
7. Optionally launches an AI assistant (`--assistant`).

## Targets

The interactive picker has Linux, Mac, and Microcontrollers tabs, matching `wendy install`. Press Tab or Shift+Tab to switch tabs. Under Linux, choose Edge AI, Unitree G1, Unitree Go2, or ROSMaster to see that group's projects. Edge AI contains general Linux edge applications. Robot groups appear when the catalog has projects for them. Mac and Microcontrollers offer macOS and ESP32 projects.

Press Enter to open a group, then select a project. **Back to deployment groups** returns to the group picker. **No template** starts manual setup. A bare `--template` also uses the groups, with projects limited to `--target` when supplied. A concrete `--template <name>` skips group browsing.

The ESP32 project list shows each template's **Runtime**. WebAssembly is experimental, so init prints a warning before scaffolding a WebAssembly starter or template. In the wizard, press **Y** to continue or **Enter** or **N** to go back. Headless runs and commands that name a template continue after the warning.

Catalog authors can set a Linux template's optional `deployment` field in `meta.json` to `edge-ai`, `unitree-g1`, `unitree-go2`, or `rosmaster`. Existing catalogs work without this field: `g1-*` and `go2-*` projects go into their robot groups, `rc-car` and `rosmaster-*` projects go into ROSMaster, and other Linux projects go into Edge AI.

| `--target` | `platform` written to `wendy.json` | Languages |
|---|---|---|
| `wendyos` | `linux` | `swift`, `python` |
| `darwin` (aliases: `mac`, `macos`) | `darwin` | `swift` (plain wizard), `mojo` (via templates) |
| `wendy-lite` | `wendy-lite` | `c` (native), `swift` (WASM) |

Templates may offer additional languages (for example `rust`, `node`, or `cpp`) on a `wendyos` target; the plain wizard writes `swift` or `python`. On a `darwin` target the plain wizard writes `swift`; `mojo` is accepted when a catalogued Mojo/MAX template such as `mac-llm` provides it.

**Language resolution.** `wendy-lite` accepts `c` for native apps and `swift` for WASM apps. `darwin` accepts `swift` or `mojo`; with a template, the language must be one the template offers, and an unsupported choice is rejected with the languages it does offer.

Run `wendy init --target wendy-lite --language c` in the project directory to scaffold a native ESP-IDF app. The interactive wizard offers C and Swift, and scripts that omit `--language` default to Swift/WASM. Use `wendy run` with a native-enabled device to configure, build, and deploy a native app.

## Flags

### Project flags

| Flag | Description |
|---|---|
| `--app-id <id>` | Application ID written to `wendy.json`. Creates a subdirectory of that name. |
| `--here` | Scaffold into the current directory instead of creating a subdirectory. With no `[app-id]`/`--app-id`, infers the app ID from the current directory's name. |
| `--target <name>` | Target platform: `wendyos`, `darwin`, or `wendy-lite`. Required when running non-interactively. |
| `--language <name>` | Project language. The plain wizard supports `swift` or `python` on WendyOS, `c` or `swift` on Wendy Lite, and `swift` on macOS. Templates may offer more languages. |
| `--git-init <yes\|no>` | Initialize a git repo in the project directory. |

### Template flags

| Flag | Description |
|---|---|
| `--template [<name>]` | Scaffold from a template. Passing it **without** a value opens a picker filtered by target, auto-selecting when only one template exists for the target. With a value, `--target` becomes optional: it is inferred when the template's metadata maps to exactly one target. |
| `--branch <name>` | Branch of the templates repo to read templates from. |
| `--force` | Allow template files to replace existing files in the destination. Requires `--template`. Unrelated files are retained. |
| `--var KEY=VALUE` | Override a template variable. Repeatable. |

### Entitlement flags

| Flag | Description |
|---|---|
| `--entitlement <name>` | Entitlement to enable. Repeatable or comma-separated. |
| `--all-entitlements` | Enable every entitlement. Requires the field flags below for `gpio`, `i2c`, and `persist`. |
| `--no-extra-entitlements` | Skip the entitlement prompts and write only the default `network` entitlement. |
| `--gpio-pins 17,27,22` | Pins for the `gpio` entitlement. |
| `--i2c-device /dev/i2c-1` | Device path for the `i2c` entitlement. |
| `--persist-name <id>` | Storage namespace for the `persist` entitlement. |
| `--persist-path /data` | Mount path for the `persist` entitlement. |

Passing any entitlement flag suppresses the interactive entitlement prompts entirely — the flags become the complete answer.

### Framework flags

| Flag | Description |
|---|---|
| `--framework <name>` | Framework to enable under `wendy.json`'s top-level `frameworks` key. Repeatable or comma-separated. Currently accepts `ros2`. |
| `--ros2-domain-id <n>` | ROS 2 domain ID, `0`–`232`. Default: derived as a stable hash of the app ID. |
| `--ros2-rmw <impl>` | ROS 2 middleware: `cyclonedds` (default), `fastrtps`, `connextdds`, or `gurumdds`. |
| `--ros2-distro <name>` | ROS 2 distribution, e.g. `humble` (default) or `jazzy`. Lowercase letters and digits, starting with a letter. |
| `--ros2-scope <scope>` | Who can see the app's topics: `app` (only this app), `device` (default, every app on the device), `peripherals` (the device and hardware attached to it, such as a robot), or `network` (the device's networks). |
| `--ros2-discovery-scope <scope>` | Deprecated, use `--ros2-scope`. `app` writes scope `device`, `host` writes scope `network`. |

See [Frameworks](#frameworks) below.

### AI assistant flags

| Flag | Description |
|---|---|
| `--assistant <claude\|codex\|skip>` | Launch an assistant in the new project after scaffolding. `claude` and `codex` must be on `PATH`. |
| `--install-claude-skills` | Install the Wendy Claude skills before launching Claude. Requires `--assistant=claude`. |

## Frameworks

`wendy.json` has a top-level [`frameworks`](/docs/reference/app-configuration#frameworks) key, separate from `entitlements`, for framework-level configuration. ROS 2 is the only framework today.

`wendy init` fills it in three ways:

**Flags.** Pass `--framework ros2`, or any `--ros2-*` flag on its own (which implies `--framework ros2`):

```sh
wendy init \
  --app-id go2-network-bridge \
  --target wendyos \
  --language swift \
  --framework ros2 \
  --ros2-rmw cyclonedds \
  --ros2-scope peripherals \
  --assistant skip
```

This writes:

```json
{
  "frameworks": {
    "ros2": {
      "rmw": "cyclonedds",
      "scope": "peripherals"
    }
  }
}
```

Values are validated against the same rules `wendy.json` itself enforces, so a typo fails immediately at `init` rather than surfacing later from `wendy run` or `wendy device ros2`.

**Interactively.** On a `wendyos` target, when no entitlement flags and no framework flags were passed, the wizard asks whether the app uses ROS 2 and then walks through middleware, scope, and domain ID (not asked for scope `app`, which uses the app's own domain). The distro is left at its default; edit `frameworks.ros2.distro` in `wendy.json` to change it.

**By hand.** Add the `frameworks` key to `wendy.json` yourself at any point; `wendy run` picks it up on the next deploy.

Frameworks are WendyOS-only. `--framework ros2` with `--target darwin` or `--target wendy-lite` is rejected — neither target runs the ROS 2 container image.

### With `--template`

Entitlement and framework flags are merged into the template's own `wendy.json` after it is scaffolded, and in both cases **the template's configuration wins where it is more specific**:

- `--entitlement` values already covered by the template are skipped; the rest are appended.
- `--framework`/`--ros2-*` are written only if the template does not already configure `frameworks`. A template that ships its own `frameworks` block keeps it, and the flags are dropped. A `frameworks` key that configures nothing (`null`, `{}`, or an object whose members are all `null`) does not count as configured, so the flags still apply.

`wendy init` reports what it merged in its summary (`Frameworks added from flags: ros2`).

## Non-interactive and headless use

`wendy init` detects whether a real terminal is attached. In CI, in scripts, and under AI agents there is none, so the interactive pickers are skipped rather than failing on a TTY that cannot be opened. Instead the CLI prints the choices as plain text and exits with an error naming the flag to pass:

- **No `--target`** — prints the available targets, then errors with `--target is required when running non-interactively`. With `--template <name>`, the target is inferred when the template's metadata maps to exactly one target; otherwise the error lists only that template's targets.
- **Bare `--template` with no value** — prints the templates available for the selected target, then errors with `--template requires a value when running non-interactively`. If the target has exactly one template it is auto-selected instead; if it has none, the error is `no templates available for <target>`.
- **Template with several languages and no `--language`** — prints the languages available for the template, then errors with `--language is required when running non-interactively`. A single-language template is auto-selected with a notice.
- **No app ID** — errors with `an app ID is required when running non-interactively`; pass `--app-id` or the `[app-id]` argument.

So discovering the valid values is a matter of running the command and reading the list:

```sh
$ wendy init
Available targets:
  WendyOS - Full Linux-based edge device (Jetson, Raspberry Pi, ...)
  macOS - Native macOS app deployed to Wendy Agent for Mac
  ESP32 - Native ESP-IDF and WebAssembly apps
Error: --target is required when running non-interactively (valid: wendyos, darwin, wendy-lite)

$ wendy init --app-id my-app --target wendyos --template
Available templates for wendyos:
  simple-api - Minimal HTTP API
  fullstack - Web UI plus API
Error: --template requires a value when running non-interactively; pass --template=<name> using one of the templates listed above
```

For a fully scripted run, supply every choice as a flag. `--no-extra-entitlements` and `--assistant skip` are what suppress the remaining prompts:

```sh
wendy init \
  --app-id my-app \
  --target wendyos \
  --language swift \
  --no-extra-entitlements \
  --assistant skip
```

## Examples

```sh
# Scaffold from a template, picking the language interactively
wendy init --template simple-api

# Target and language inferred from the template's metadata
# (go2-rc supports only WendyOS + Python, so neither is asked)
wendy init go2-app --template go2-rc

# Non-interactive template scaffold with a variable override
wendy init --app-id my-api --template simple-api --language rust --var PORT=8080

# A template from a branch of the templates repo
wendy init --template simple-api --branch feature/new-template

# WendyOS Python app with persistent storage
wendy init \
  --app-id demo-app \
  --target wendyos \
  --language python \
  --entitlement gpu,usb,persist \
  --persist-name demo-data \
  --persist-path /data \
  --assistant skip

# WendyOS app with GPIO and I2C
wendy init \
  --app-id edge-sensors \
  --target wendyos \
  --language swift \
  --entitlement gpio,i2c \
  --gpio-pins 17,27,22 \
  --i2c-device /dev/i2c-1 \
  --assistant skip

# Optional Wendy Lite Swift/WASM scaffold
wendy init \
  --app-id lite-app \
  --target wendy-lite \
  --no-extra-entitlements \
  --assistant skip

# Native macOS app for Wendy Agent for Mac
wendy init \
  --app-id mac-llm \
  --target darwin \
  --language swift \
  --template mac-llm \
  --assistant skip

# The same template as a native Mojo/MAX app (run.command on the Mac agent)
wendy init \
  --app-id mac-llm \
  --target darwin \
  --language mojo \
  --template mac-llm \
  --assistant skip

# ROS 2 app that talks to a robot attached to the device
wendy init \
  --app-id go2-robot-app \
  --target wendyos \
  --language swift \
  --framework ros2 \
  --ros2-rmw cyclonedds \
  --ros2-scope peripherals \
  --assistant skip

# Start Claude in the new project with the Wendy skills installed
wendy init \
  --app-id ai-app \
  --target wendyos \
  --language python \
  --entitlement gpu,audio \
  --assistant claude \
  --install-claude-skills
```

## Related

- [`wendy.json`](/docs/reference/app-configuration) — every field `wendy init` can write.
- [`wendy project entitlements add`](./project/entitlements/add.md) — add entitlements after init.
- [Wendy for ROS 2](/docs/integrations/ros2) — inspect and debug the ROS 2 app you just scaffolded.
- [`wendy run`](./run.md) — build and deploy the new project to a device.
