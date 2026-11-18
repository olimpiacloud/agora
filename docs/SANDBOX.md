# Sandboxed workspaces

Chrome and every app launched in a sandboxed workspace run in a confined view of the host. New workspaces are sandboxed by default (`agora serve --sandbox-default`, on unless set to `false`). Without the default, set `"sandbox": true` in the workspace config:

```json
POST /v1/workspaces
{"name": "untrusted", "start": true, "config": {"sandbox": true}}
```

## Default

With `--sandbox-default` on, `POST /v1/workspaces` sets `"sandbox": true` unless the request sets `"sandbox": false` and comes from the admin. Cursors cannot opt out: their `"sandbox": false` is ignored, and a workspace created by a cursor whose own workspace is sandboxed is always sandboxed. Existing workspaces keep the config they were created with.

At startup the daemon runs the sandbox helper once with `true`. If the daemon is not root with an apps user, or the kernel lacks something the helper needs, it logs why and creates new workspaces without the sandbox.

## What it does

Each sandboxed process starts through `agora sandbox-exec`. The daemon re-runs its own binary in new mount, PID, IPC and UTS namespaces (Linux features that give a process its own view of mounts, process IDs, shared memory and hostname). The helper then does the following:

- Mounts the whole system read-only, without setuid bits and without device files.
- Hides every top-level directory except the system ones (`/usr`, `/etc`, `/opt`, `/bin`, `/sbin`, `/lib*`, `/var`, `/sys`, `/dev`, `/proc`, `/snap`) behind empty tmpfs mounts. That covers `/root`, `/home`, `/tmp`, `/run`, `/mnt`, `/srv`, `/projects` and so on.
- Also hides `/var/lib` (which holds `/var/lib/agora`, Docker and databases), `/var/log`, `/var/tmp`, `/var/spool`, `/var/mail`, `/var/www`, `/var/backups` and `/var/opt`, plus the Agora home directory wherever it lives.
- Binds back, read-write, only what the workspace needs: its own directory (`workspaces/<id>`, which contains its home and run directory), its Chrome profile, and its own X socket.
- Keeps DNS working when `/etc/resolv.conf` is a symlink into a hidden directory, as with systemd-resolved (`/run/systemd/resolve/stub-resolv.conf`), NetworkManager or resolvconf: it binds back, read-only and at the same path, the directory that holds the real file (`/run/systemd/resolve` on Ubuntu), or only the file when it sits directly in a hidden top-level directory. A directory bind follows the atomic renames the resolver uses to update the file; a file bind would keep the old copy. When `/etc/resolv.conf` is a regular file nothing is bound. Without this, Chrome has no resolver and every navigation fails with `ERR_NAME_NOT_RESOLVED`. Every time Chrome starts in a sandboxed workspace, the daemon also runs `cat /etc/resolv.conf` through the same sandbox. If the file is unreadable or lists no `nameserver`, it logs the reason, publishes a `browser.dns_unavailable` event, and reports the reason as `dns_error` in `GET /v1/workspaces/<id>` (`workspace_info`), in `browser_open` results, and appended to `ERR_NAME_NOT_RESOLVED` navigation errors.
- Replaces `/dev` with a minimal one: a tmpfs holding `null`, `zero`, `full`, `random`, `urandom` and `tty` (bound from the host), a private `devpts` instance with `/dev/ptmx`, a private `/dev/shm`, and the `/dev/fd`, `/dev/stdin`, `/dev/stdout` and `/dev/stderr` links. No other host device is reachable.
- Gives the workspace a private `/tmp`, and a `/proc` that shows only its own processes. Its apps cannot see, signal or ptrace processes outside the workspace, even though other workspaces run as the same `agora` user. This holds in one direction only: apps of an unsandboxed workspace run in the host PID and IPC namespaces as that same user, so they can signal every process of the apps user, sandboxed workspaces included (and ptrace them where the kernel's Yama `ptrace_scope` allows it).
- Drops to the unprivileged apps user with no supplementary groups and an empty capability bounding set, then runs the program. The helper stays as PID 1, reaps zombies and forwards SIGTERM, SIGINT and SIGHUP.

Chrome's own sandbox keeps working: its renderers still run under seccomp-bpf (a kernel filter on system calls) in their own user namespace. `TestSandboxedWorkspace` in `e2e/sandbox_test.go` checks this, together with the uid, the hidden paths, the read-only system, the minimal `/dev` and the process isolation. `TestWorkspacesAreSandboxedByDefault` checks the default.

## Why not bubblewrap

We tried bubblewrap first. On Ubuntu 24.04 and later, the AppArmor profile `bwrap-userns-restrict` confines every process started from `/usr/bin/bwrap` with `unpriv_bwrap`, which denies all capabilities. This applies even when the caller is root. Chrome inside it cannot create its user-namespace sandbox, falls back to the setuid helper, and aborts. The only bwrap options are disabling Chrome's sandbox or editing the system AppArmor policy, and we accept neither. The helper does the same mount setup as bwrap, in about 250 lines of Go, from the unconfined `agora` binary.

## Limits

Be honest with yourself about what this protects against.

- **Requires root.** The daemon must run as root with an apps user (the default for `agora.service`). Otherwise, new workspaces are created without the sandbox, and starting one with `"sandbox": true` fails.
- **Network is shared.** Sandboxed processes use the host network namespace. They can reach `127.0.0.1` services, including the Agora API (which still requires a token) and any other local server. Do not run unauthenticated local services next to untrusted workspaces. DNS depends on this too: the systemd-resolved stub (`nameserver 127.0.0.53`) is reachable only because the network namespace is shared. A private network namespace (plan 025, today `AGORA_EXPERIMENTAL_NETNS=1`) must give the workspace its own reachable resolver, for example by writing its own `resolv.conf`, or DNS breaks again.
- **The X server is not sandboxed.** Xvfb runs outside the sandbox as a dedicated user (`agora serve --x-user`, default `agora-x`, created by the installer), neither root nor the apps user. A bug in the X server does not give root, and apps, even unsandboxed ones, cannot signal or ptrace another workspace's Xvfb, attach its screen-capture shared memory (handed to the X user, mode `0600`), or replace its socket in `/tmp/.X11-unix`. The cookie file is owned by the X user with the apps user's group (mode `0640`), and the daemon only dials a display socket owned by, and served by a process running as, the X user. If the X user does not exist, the daemon logs why and runs Xvfb as root. X11 offers no isolation between clients on the same display. Every app in the workspace can read the screen and inject input into every other window of that workspace. Displays of other workspaces need their own cookie, which is not visible inside the sandbox.
- **Readable system files stay readable.** `/etc` and `/usr` are visible read-only. Anything world-readable there (configs, installed tools) can be read. Secrets must not live in world-readable files under those paths.
- **Same user, same kernel.** All workspaces run as one apps user and share the kernel. A kernel exploit or a Chrome sandbox escape plus a kernel bug escapes the sandbox. For hostile code, use a VM or a separate machine.
- **No resource limits by itself.** CPU and memory limits come from the workspace cgroup (`budget`), not from the sandbox.
- **Launched agents are not sandboxed.** Agent processes started by `cursor_spawn` (`claude`, `codex`) run as the daemon user, because they need its credentials. The sandbox covers Chrome and `desktop_launch` apps only.
- **D-Bus is unavailable.** `/run` is hidden (except the resolver directory above), so apps that need the system or session bus lose those features.
