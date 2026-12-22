# `wendy app create`, `lifecycle`

Creates an app in Wendy Cloud. It asks for the app's name, description, and
access. If the server supports release retention settings, you can choose a
policy. Review your answers and confirm to create the app.

```sh
wendy app create
wendy app create --name "Line camera" --app sh.acme.line-camera --access ana@example.com=developer --yes
```

In a project folder, the name and app id start as the `appId` in
`wendy.json`. Each answer has a flag; with all of them nothing is asked.
Without a terminal, a missing `--name` or `--app` is an error, and `--yes`
is required, and without lifecycle flags the app uses the organization
default.

| Flag | Description |
|------|-------------|
| `--name` | Name, shown in lists and on devices (required) |
| `--app` | App id: lowercase letters, digits, dots and hyphens. Use the same id in your project's `wendy.json` (required) |
| `--details` | What the app does |
| `--notifications` / `--no-notifications` | Whether the app may send notifications; people with access to it can receive them (default: none) |
| `--access <who>=<role>` | Give access on this app (repeatable). Who is a member's email, or a group as `<realm-issuer>#<group>`. Role is `owner`, `developer`, `operator` or `viewer` |
| `--keep-tagged`, `--keep-untagged`, `--untagged-max-age-days` | Lifecycle: this app's own policy, up to your organization's limits. A value not given follows the organization default |
| `--org-default` | Lifecycle: use the organization default |
| `--yes` | Create without asking to confirm |
| `--cloud-grpc` | Cloud gRPC endpoint of the session to use |

You are the app's owner. Tab switches between People, Groups, and Role.
In People, press `/` to search by name or email and Enter to browse matches.
Use Space to select a role or toggle recipients, then Enter to continue.

If your organization role doesn't allow
notifications, the app is created without them; ask an admin.

The app has no release yet. Publish its first one from the project folder:

```sh
wendy app publish --app <id> --tag 1.0.0
```

## Lifecycle policy

Old releases of an app are deleted by its lifecycle policy: keep the newest
tagged releases, and the newest untagged releases up to an age. A release
that a deployment uses is always kept. The limits come from your
organization's settings and plan.

```sh
wendy app lifecycle <app>                          # the policy, where it comes from, and its limits
wendy app lifecycle <app> --keep-untagged 20 --yes # change one value for this app
wendy app lifecycle <app> --org-default --yes      # use the organization default again
```
