# `wendy app secret`

Sets a password or key an app needs, encrypted on this computer. Wendy Cloud
never receives the value, and no command shows it again.

```sh
wendy app secret set <app>/<NAME>                  # asks for the value
wendy app secret set <app>/<NAME> --yes < key.pem  # reads it from a file
wendy app secret share <app>/<NAME>                # gives another session access
wendy app secret list <app>
```

Setting a secret needs an [approved session](../registry/key.md#sessions).
`set` creates a new version, at most 16 KiB of text. Before it is saved you
confirm the approved sessions that can use it.
With `--yes` it is shared only with this computer and each `--reader <key-id>`.

`share` gives other approved sessions access to the current version, or to
`<NAME>@<version>`, without changing it. You confirm each one by name, or name
them with `--reader <key-id>`.

The app reads the value from the read-only file `/run/secrets/<NAME>` once a
deployment selects it with [`--secret`](./deploy.md). A deployment keeps
its version until you update it with `--secret NAME`.

The native CLI signs app-secret requests and verifies readback with the
`https://cloud.wendy.sh/broker` audience. Self-hosted brokers requiring a
different audience are unsupported by these commands.
