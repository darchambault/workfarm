# workfarm

Run heavy jobs (Unity test suites and Unity player builds) on another computer on the LAN.

You run `workfarm` on your own machine (the controller). It ships the project's files to a daemon on the worker and runs the job there under the worker's own [workgate](https://github.com/darchambault/workgate) queue. Live output and the exit code come back as if the job ran locally.

The daemon announces itself on the network, pairs once with mutual TLS, and keeps a warm working copy per source folder. The controller keeps that copy current in the background, so a run usually has nothing left to send. Self-update from the controller with signed releases comes in a later milestone.

Status: milestone 3 of 6 (discovery and background sync). Self-update, Unity requirements and incremental player pulls come next.

## Quick start

On the worker (it needs `workgate` on `PATH`):

```sh
workfarm daemon                 # listens on TCP 47820
```

On your machine:

```sh
workfarm pair                   # finds the unpaired worker on the network, prints a code such as Q3JD-RLTA
workfarm pair 192.168.1.20      # or by address, where multicast does not reach
```

Back on the worker, check the code and approve it:

```sh
workfarm pending                # shows the same code
workfarm approve Q3JD-RLTA
```

Then, in a project that has a `workfarm.toml`:

```sh
workfarm run -- powershell -File tools/validate.ps1 -Scope Full -SkipUnity
```

`run` exits with the job's exit code, or 255 if the connection to the worker is lost. The job keeps running there either way: closing the controller, Ctrl+C, a dropped network or a sleeping laptop only detach from it.

```sh
workfarm run --detach -- powershell -File tools/validate.ps1 -Scope Full -SkipUnity
workfarm jobs                   # your jobs on every worker
workfarm attach 6af71e          # replay the log from the start, follow it, pull results
workfarm cancel 6af71e          # stop it; a queued job leaves the queue
```

`--host auto` picks the worker for you: among paired workers that answer and have what the `[[allow]]` entry requires (`min_ram_gb`, a GPU), the one with the shortest workgate queue on the job's working copy and resources, then the most free cores. It prints how it weighed each one. A worker named with `--host` that lacks a requirement refuses the job and says what is missing.

Background sync: after a run, the controller leaves a `workfarm watch` running for the project. It watches the folder and, a moment after files stop changing, sends every paired worker what it lacks, so the next run starts at once. It stops after 8 hours without a change; `workfarm watch --stop` ends it sooner, and `WORKFARM_WATCH=0` keeps `run` from starting one. Writes under `.git`, `.workfarm` and preserve folders are ignored.

A job is named by its id (`20261227-145838-6af71e`) or its last six characters. `attach` exits with the job's exit code, and 130 for a canceled job. Each run, attach and `results` also saves the whole log as `.workfarm/results/<host>/<job>.log`.

## Commands

```text
Controller:
  workfarm pair [<address>[:port] | <name>] [--name <name>]
  workfarm discover           workers announcing themselves, paired or not
  workfarm hosts
  workfarm unpair <name>
  workfarm run [--host <name>|auto] [--detach] [--pull <path>]... -- <command> [args...]
  workfarm attach <job>       replay the log, follow it to the end, pull results
  workfarm logs <job>         print the log so far
  workfarm cancel <job>       stop a queued or running job
  workfarm jobs [--host <name>] [--limit <n>]
  workfarm results <job>      pull an ended job's results and log (lost jobs too)
  workfarm sync [--host <name>]  send the project's changes now
  workfarm watch [--idle <d>] [--stop | --status]

Worker:
  workfarm daemon [--listen <addr>] [--workgate <path>] [--stay-awake]
  workfarm pending [--open [<duration>]]
  workfarm approve <code> | workfarm reject <code>
  workfarm unpair --controller <id>

Either:
  workfarm id | workfarm version
```

Discovery is mDNS/DNS-SD: each daemon announces `_workfarm._tcp` with a TXT record of its id (certificate fingerprint), version, protocol range, OS, cores, RAM, free disk, GPU and queue length. It only says where a daemon is and what it has. Trust still comes from pairing alone: every connection checks the pinned certificate, so a forged announcement leads nowhere. When a paired worker's saved address stops answering, the controller looks for its certificate on the network and saves the new address. The daemon needs UDP 5353 open to be found. Where multicast does not reach (other subnets, VPNs, Wi-Fi with client isolation), pair by address.

Queue lengths come from `workgate status --json`. With a workgate too old to have it, a worker counts only its own workfarm jobs, and says so.

## workfarm.toml

Each project declares its file set, the folders the worker keeps, an optional prepare hook, the commands it allows and the results to bring back:

```toml
[files]
exclude  = ["art/avatars/**"]          # on top of .gitignore
preserve = ["Library/**", "**/bin/**", "**/obj/**", ".artifacts/**"]

[prepare]
command = ["powershell", "-NoProfile", "-File", "tools/workfarm-prepare.ps1"]

[[allow]]
name    = "contracts-full"
command = ["powershell", "-File", "tools/validate.ps1", "-Scope", "Full", "-SkipUnity", "*"]
pull    = [".artifacts/validation"]
resources = []                         # extra workgate resources, e.g. ["gpu"]
```

- **File set.** In a git work tree: tracked files plus untracked files that are not ignored, uncommitted changes included. Without git: `[files].include` (default everything) minus `exclude`. Secret files (`.env*`, `*.pfx`, `*.pem`, `*.key`, `id_*`, `credentials*.json`, `.claude/settings.local.json`) never leave the controller.
- **Preserve.** Folders the worker keeps between runs (build output, Unity Library). They never enter a snapshot, materializing never touches them, and a run refuses to start if the file set includes one.
- **Allowlist.** A command must match an entry: fixed arguments equal, and a final `"*"` takes any further arguments. Arguments are passed as a list, never through a shell. An allowed command must not take workgate locks itself; the daemon already holds them.
- **Results** from `pull` (and `--pull`) land in `.workfarm/results/<host>/<job>/`, never in the project's own artifact folders.

## How a run works

1. The controller hashes the file set (a cache keyed by size and mtime skips unchanged files), asks the worker which blobs it lacks, and streams only those, zstd-compressed, into the worker's content-addressed store.
2. The daemon checks the command against the snapshot's `workfarm.toml` and starts `workgate run <working-copy-slug>[,resources] -- workfarm exec <job>`. The job waits in the worker's normal queue.
3. Inside the hold, `workfarm exec` brings the working copy to the snapshot: unchanged files are left untouched (mtime included), changed files are written through a temporary name, files a previous snapshot held are deleted, files a job changed are restored, and files workfarm never wrote are never deleted. Then it runs the prepare hook and the command, and hashes the pull paths into the store before the hold ends.
4. Output streams back live; the outputs come back through the controller's own store, so only blobs it lacks travel.

While a job runs, the daemon blocks idle sleep on Windows. The display can still turn off. With `--stay-awake`, it blocks idle sleep for as long as it runs on AC power, so a worker whose daemon starts at logon is reachable whenever its user is logged in and sleeps normally otherwise.

If the daemon itself stops (sign-out, reboot, crash), the jobs it was running end with it: workgate's Job Object takes the command down and the queue frees the working copy. When the daemon starts again it marks them `lost`; their logs end where the worker stopped, and `workfarm results` still fetches them. Resubmit a lost job.

## Security

Discovery (later) only says where a daemon is; trust comes only from pairing. Both sides pin each other's self-signed certificate, and every connection is mutual TLS 1.3 against the pins. An unknown controller is dropped during the TLS handshake unless the worker's pairing window is open: while no controller is paired yet, or for 15 minutes after `workfarm pending --open`. Even then it can only request pairing; a person at the worker approves the code, which covers both certificates, so a machine in the middle shows a different code.

The allowlist guards against mistakes, not against a paired controller: it travels in the snapshot. Pair only controllers you trust to run code on the worker. The daemon runs as the logged-in user and writes only inside its data folder.

## Data

`%LOCALAPPDATA%\workfarm` (or `$WORKFARM_HOME`):

- `controller\` identity, `hosts.toml` (paired workers, also the manual host list), hash cache, store.
- `daemon\` identity, `controllers.json`, pending requests, store, `work\<controller>\<slug>\` working copies, `jobs\<id>\` logs and results.

## Building

```sh
go build ./cmd/workfarm
go test ./...
```

`go generate ./internal/wfpb` regenerates the protocol code (needs `protoc`, `protoc-gen-go` and `protoc-gen-go-grpc`).

## License

MIT
