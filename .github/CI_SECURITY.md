# CI security boundaries

Build and test jobs use read-only repository tokens. Only release and reporting
jobs receive the write permissions they need. Checkout does not persist tokens
in the changed build/test workflows. The release job retains authenticated Git
because it pushes release tags and Homebrew changes. Its Homebrew App token is
limited to that repository and contents/pull-request writes.

Swift lint runs PR code without a write token. A separate job posts its bounded
output as data, without checking out the PR. The E2E analyzer builds and runs its
tools from the PR base commit. It materializes the actual tested `github.sha` (including a PR's synthetic
merge) as validated raw Git blobs in an isolated read-only data repository.
Private Git metadata disables hooks and working-tree conversions. No tested
files enter the trusted package; aggregation/review receive `--repo` and report
also receives `--repo` for tested identities while templates stay trusted. Review harness startup remains in the tooling repository. A PR's script, Swift, or
dependency changes therefore never run beside the review credentials. This does
not stop a same-repository PR that edits the workflow itself (see below). The
base aggregator reads the PR's attempt artifacts, so a change to their format
must stay readable by the previous aggregator, or that PR's analysis fails until
it merges. Artifact identifiers must be a single bounded path component.

Actions use full commit SHAs, and Renovate proposes their updates. The Arch
Linux release container is pinned by digest. Dependabot does not update
`docker://` references, so refresh that digest by hand. The AUR job runs a full
`pacman -Syu` so the aging image cannot fail as a partial upgrade. Version tags
were resolved through their upstream repositories; this change does not upgrade
action major versions.

Renovate (`renovate.json5`) opens version updates for the directories Dependabot
covered and advisory fixes for every manifest in the repository, from the
repository's Dependabot alerts and from OSV. It replaces Dependabot fully:
"Dependabot security updates" is off and "Dependabot alerts" stays on as
Renovate's data source. A weekly lockfile refresh covers npm and uv dependencies
that appear only in a lockfile, within their allowed ranges. Renovate opens no
fix for Swift packages: their advisories show as Dependabot alerts, fixed by hand.

The pre-release `Local: Ubuntu 24` check audits all workflows and composite actions
with zizmor 1.32.0, blocking high-severity, high-confidence findings. It runs the
E2E suite even when the audit fails, then fails the job. The Go test aggregate
also fails when this audit fails or is skipped. Both gates run
`.github/scripts/workflow-audit.sh`, which installs zizmor by hash from
`workflow-audit-requirements.txt`; update the version and hashes together. The
CLI is used directly because the vendor action does not expose the `--no-config`
and `--no-ignores` flags needed to prevent inline exclusions from suppressing
this gate. Lower confidence findings still require manual review. A passing
scanner is not proof that a workflow is safe.

Run the local checks (Python 3.11 or later) with:

```sh
bash .github/scripts/workflow-audit.sh
python3 .github/scripts/swift_e2e_gate_test.py
```

## Controls outside this repository

On 2026-11-12, all 85 non-archived public repositories in `wendylabsinc` were
verified to require approval for every external contributor's fork workflows.
The default-branch ruleset requires an independent review, stale-review dismissal,
code-owner approval, and the latest push to be approved. Its required check is
bound to the GitHub Actions App. These settings must remain enabled.

A same-repository writer can change a workflow on another branch and request
repository secrets. Main-branch review rules and read-only token defaults do not
prevent that. Signing, release, and cloud credentials need protected environments
or cloud-side trust conditions bound to approved refs and workflows. Never accept
an arbitrary branch's OIDC token merely because its repository name matches.

Persistent runners and caches require separate review. The self-hosted Macs
share no build output between runs through artifacts or caches; each job builds
incrementally in a directory on that Mac's disk, one folder per ref; a run
deletes only inside its own ref's folder (`.github/scripts/mac-build-dir.sh`).
This separates refs only for unmodified workflows: a modified workflow on
another branch runs arbitrary code on the Mac, as it already could. Restrict runner groups to
approved workflows and refs; do not share a writable cache or machine between
unreviewed PR code and releases. Workflow `if` conditions alone cannot enforce
this because a contributor can propose changes to those conditions.

Organization runner-group policy and audit-log access were unavailable to the
CLI token during this review. Cloud IAM, runner host isolation, and every
repository secret's scope have not been certified by these workflow checks.

## When checks run

PRs report the existing required `Shared gRPC API contracts` context on every
change, so path filters cannot leave branch protection waiting forever. A single
Linux Go job runs short unit tests for Go, Proto, module or test-setup changes,
including the nested Babel module. Race tests and platform fixtures stay at
pre-release. Swift
lint, documentation previews, and the offline agent-evaluation harness retain
their own relevant path filters. The AI security review runs when a PR carries
the `review: security` label; Renovate PRs still run the secretless dependency
policy on every push. The other AI review triggers are unchanged.

The full Go suite (including race tests, cross-platform regressions, plugin
launchers and automation fixtures), Swift builds/tests, Swift
E2E, SBOM tests and the SO-101 simulator suite run through `build.yml` before
publishing. PRs run the simulator suite only when the runtime image or the
desktop viewer changes. The `Pre-release
checks` job requires every suite and the template tests to succeed. A failed,
cancelled or skipped suite blocks GitHub releases, agent uploads, installer
uploads and Linux repository publication. This applies to both pre-releases on
main and manually published stable releases. One exception: a stable release of
a commit whose push build on main already passed skips the validation suites and
reuses that result. The passed run is found through the GitHub API (same
workflow file, push event, main, success, same head SHA); everything else,
including the template and device integration tests, still runs. The stable
release's separate hardware-integration gate and its explicit override remain in
place. A push build is cancelled at its first failed validation job, because it
can no longer publish; dispatch with `publish: false` to see every failure.

Each suite can still be dispatched manually. To run the complete build and
validation without publishing, dispatch **Build products and release** with
`publish: false`. Dependency scans run daily and on PRs, where no gate needs them; stable releases block on them unless `skip_dependency_scan` is checked. Nested Go, Swift, security and SBOM suites use per-run concurrency
groups so a manual check or scheduled refresh cannot cancel release validation;
the parent build controls cancellation of superseded main builds.
