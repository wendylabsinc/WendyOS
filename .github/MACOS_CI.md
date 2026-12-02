# Self-hosted macOS CI

The `wendy-mac` group runs builds on Apple Silicon Macs. Jobs use the runner's
active Xcode installation. They do not download Xcode, select a version, change
`xcode-select`, or override `DEVELOPER_DIR`.

Install Xcode and the iOS simulator runtime on the runner before starting its
service. Complete any license prompts and run the first-launch command below
to install system components such as CoreSimulator.
The active installation must support the SDKs and Swift features used by the
repository.

Provision base tools as the runner account in an interactive terminal:

```sh
sudo xcodebuild -runFirstLaunch
xcodebuild -downloadComponent MetalToolchain
xcodebuild -downloadPlatform iOS
bash .github/scripts/provision-macos-ci.sh --base
```

The script installs Homebrew and Command Line Tools when absent, then Git and
Python 3.12. Initial Homebrew setup can need administrator access. Ordinary
Homebrew package installation runs as the runner account. Provision machines
one at a time with their runner services stopped, then restart the service.
Build jobs install additional formulae such as libusb, xcodegen, and archive tools.

The Swift tests exercise the real Keychain and Secure Enclave. The runner
account must have an unlocked login keychain. Unlock it interactively as that
account with `security unlock-keychain ~/Library/Keychains/login.keychain-db`;
do not pass the password through workflow logs or commit it to configuration.
The existing macOS disk-image regression job also requires noninteractive sudo
to execute its disposable disk fixture. Allow the exact command and temporary
executable path for each runner installation in a drop-in file, created with
`sudo visudo -f /etc/sudoers.d/wendy-ci`. For example, with the runner account
`wendy` and installation `/Users/wendy/actions-runner`:

```sudoers
wendy ALL=(root) NOPASSWD: /usr/bin/env WENDY_E2E_DISKIMAGE\=1 /Users/wendy/actions-runner/_work/_temp/install.test *
```

Adjust the executable path for each runner's `RUNNER_TEMP`, which is
`<work folder>/_temp`. Keep the rule out of the main `/etc/sudoers`. When several rules match, sudo
uses the last one, and macOS's `%admin ALL = (ALL) ALL` line still asks an
administrator account for a password if the rule is placed above it. The
drop-in directory is read at the end of that file. Validate with
`sudo visudo -c`, then confirm the rule applies without a password, as the
runner account:

```sh
sudo -k
sudo -n -l /usr/bin/env WENDY_E2E_DISKIMAGE=1 "<RUNNER_TEMP>/install.test" -test.v
```

The second command prints the command when the rule matches, and fails with
`a password is required` when it does not. The workflow builds this executable,
so this grants trusted CI code root access on the runner.

The shared `setup-macos-ci` action repairs missing base tools and exposes
Homebrew's Python. This avoids the hosted Python installer's sudo requirement
on self-hosted Macs. It restores a Git checkout if checkout initially fell back
to a source archive. It sets `HOMEBREW_NO_ASK=1` for subsequent steps so Homebrew
package installs do not stop at an interactive confirmation prompt.

To verify a provisioned machine:

```sh
bash .github/scripts/provision-macos-ci.sh --base
xcodebuild -version
xcrun --sdk macosx --show-sdk-path
xcrun simctl list runtimes
PATH="$(brew --prefix python@3.12)/libexec/bin:$(brew --prefix)/bin:$PATH" \
  sh scripts/test/plugin-launcher/run.sh
```

Dispatch `build.yml` with `publish: false` after pushing workflow changes to
verify the complete build and validation. A successful setup check alone does
not verify Swift compilation, native app tests, or release packaging.

Swift jobs keep their build directories under `~/Library/Caches/wendy-ci` on
each Mac (see `.github/scripts/mac-build-dir.sh`). Delete that folder to force
a clean build.
