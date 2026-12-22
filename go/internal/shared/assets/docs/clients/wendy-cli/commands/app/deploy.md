# `wendy app deploy`, `deployment`, `rotate`

Deploys a release published with [`wendy app publish`](./publish.md) to devices
through Wendy Cloud. Pick an app and release. Tab switches between Devices, Sites,
and Tags. Type a name to filter the current tab, press → to toggle a match, and
press Enter to continue with your selections. Name the deployment, choose its
configuration, then select **Run now** or **Install only**. Once you confirm the review, the CLI sends each device an instruction
signed with your operator key. Every question has a flag; with all of them
given nothing is asked. Without a terminal, a missing answer is an error that
names its flag.

```sh
wendy app deploy                     # asks each question
wendy app deploy --app <id> --release <version> --tag <tag> --site <site> --device <name> \
  --name <deployment> --config NAME=VALUE --secret NAME --run --yes
wendy app deployment show <app>/<deployment>
wendy app deployment update <app>/<deployment> --release <version> --config NAME=VALUE \
  --remove-config NAME --secret NAME --remove-secret NAME --start|--stop --add-device <name> --remove-device <name> --add-tag <tag> --remove-tag <tag> \
  --add-site <site> --remove-site <site>
wendy app deployment rollback <app>/<deployment> --to <revision>
wendy app deployment remove <app>/<deployment>
wendy app deployment resume <app>/<deployment>
wendy app rotate --deployment <deployment-id> --device <device-uuid> [--device ...]
```

- **deploy** needs the release key on this computer. Devices with verified
  registry keys receive their instructions. If a device lacks a verified key,
  fix its registration and run `deployment resume` for the pending devices. A device that already runs the app in another
  deployment moves only with `--move` (or your confirmation). Progress shows
  each device as running, installed, downloading, waiting or failed, with the
  reason. In a terminal it follows until every device is done, with no time
  limit (an offline device is a normal state); Ctrl-C leaves it and the
  deployment continues. `--wait` stays until every device is done, for at
  most `--wait-timeout` (30m by default). A device counts only once it reports
  the instruction just sent. deploy exits non-zero when a device failed or
  the wait ran out; the message names the devices still waiting, and the
  deployment continues. deployment show exits 0 when it could show the
  state, a failed device included.
- The devices are every named device, every device with a chosen tag and
  every device in a chosen site. They are worked out once, when the
  deployment or a later revision is made, and the review names each one: a
  device that joins a tag or site later gets the deployment only with the
  next revision.
- **deployment show** shows a deployment and each device's state.
- **deployment update** changes the release, configuration, run state or
  devices as one new revision. It shows what changes and asks before it
  sends anything (`--yes` skips the question). `--remove-config NAME` drops
  a setting.
- deploy, update, rollback and promote check the configuration as a device
  does (names are environment variable names, values are text, numbers or
  true/false, and names the agent sets itself are refused). Before anything
  is sent, a refusal names the setting, the rule and a command that works.
  `--remove-config NAME` on deploy leaves a release default out.
- **deployment rollback** restores an earlier revision's release,
  configuration, secret versions, run state and devices as a new revision. It
  shows what it restores before you confirm.
- **deployment remove** removes the app from every device of the deployment.
  A device that is offline removes it when it next comes online.
- **deployment resume** sends the instructions devices are still waiting
  for, for example after an interrupted change.
- **rotate** replaces the deployment key and re-sends each `--device` its
  instruction at it, at the current revision. Name every device that should keep the deployment; devices not named
  stay on the old key. Only the deployment's creator can rotate.

Changing a deployment needs its key wrapped to this machine: run it from
the machine that created the deployment.

| Flag | Question |
|------|----------|
| `--app` | 1 Which app? |
| `--release` | 2 Which release? (its version or id) |
| `--device`, `--tag`, `--site` | 3 Which devices? (repeatable; a site by name or id) |
| `--name` | 3 The deployment's name |
| `--move` | 3 Move devices from another deployment of the app |
| `--config NAME=VALUE`, `--config-file` | 4 What configuration? The release's defaults otherwise |
| `--remove-config NAME` | 4 Leave a setting out (repeatable) |
| `--secret NAME` | 4 Which [secrets](./secret.md)? The current version, or `NAME@VERSION` (repeatable) |
| `--run`, `--install-only` | 5 Should it run now? |
| `--keep-trying` | 5 How long offline devices keep trying: 7d, 30d, 60d (default) or 1y |
| `--note` | 6 Note for the history |
| `--yes` | 6 Deploy without asking for confirmation |
| `--wait` | 7 Stay until every device is done |
| `--wait-timeout` | 7 With `--wait`, stop waiting after this long (default 30m) |
| `--digest` | Refuse a release whose manifest digest is not this one |
| `--deployment` | Deployment id (rotate) |
| `--cloud-grpc` | Cloud gRPC endpoint of the session to use |
