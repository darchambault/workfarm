# workfarm

Run heavy jobs (Unity test suites and Unity player builds) on another computer on the LAN.

You run `workfarm` on your own machine (the controller). It ships the project's files to a daemon on the worker and runs the job there under the worker's own [workgate](https://github.com/darchambault/workgate) queue. Live output and the exit code come back as if the job ran locally.

The daemon announces itself on the network, pairs once with mutual TLS, and keeps a warm working copy per source folder. The controller keeps that copy current in the background, so a run usually has nothing left to send, and keeps every worker on its newest signed release.

Status: milestone 4 of 6 (self-update). Unity requirements and incremental player pulls come next.

## Quick start

On the worker (it needs `workgate`), once, as the user who will own the jobs, with `workfarm-launcher.exe` beside `workfarm.exe`:

```sh
workfarm install --release-key release.key.pub --stay-awake
```

It copies both programs to `%LOCALAPPDATA%\Programs\workfarm`, registers a logon task for the launcher, adds firewall rules for TCP 47820 and UDP 5353 on private networks (the one administrator prompt) and starts it. From then on the worker updates itself. (`workfarm daemon` alone also works, without updates.)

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

`--host auto` picks the machine for you: among paired workers that answer and have what the `[[allow]]` entry requires (`min_ram_gb`, a GPU, a Unity editor and its modules, a toolchain), and this machine itself when workgate is on its PATH, the one with the shortest workgate queue on the job's working copy and resources, then the most free cores. On a tie a worker wins. It prints how it weighed each one. A worker named with `--host` that lacks a requirement refuses the job and says what is missing.

`--host local` runs the allowed command here, in the project folder itself, as `workgate run <folder resource>[,resources] -- <command>`: nothing is sent, the results stay where the command writes them, and the prepare hook (which readies a worker) does not run. The folder's resource is its full path, lower-cased, with every run of other characters turned into a hyphen (`D:\Projects\airport` is `d-projects-airport`), or `[local] resource` in `workfarm.toml`; `[local] auto = false` keeps `--host auto` from choosing this machine for that project.

Background sync: after a run, the controller leaves a `workfarm watch` running for the project. It watches the folder and, a moment after files stop changing, sends every paired worker what it lacks, so the next run starts at once. It stops after 8 hours without a change; `workfarm watch --stop` ends it sooner, and `WORKFARM_WATCH=0` keeps `run` from starting one. Writes under `.git`, `.workfarm` and preserve folders are ignored.

A job is named by its id (`20261227-145838-6af71e`) or its last six characters. `attach` exits with the job's exit code, and 130 for a canceled job. Each run, attach and `results` also saves the whole log as `.workfarm/results/<host>/<job>.log`.

## One queue for every machine (in development)

The dispatcher replaces workgate with one queue and one set of locks for this machine and every paired worker. It decides where and when each job runs; the machines only run what they are handed and report back. Jobs still go through workgate wherever it is installed, so programs that call `workgate` directly stay safe beside it.

It is off until you start it, as two programs on your own machine, so that the dispatcher can be restarted while jobs run:

```sh
workfarm start                  # both, in the background; each is started again if it fails
workfarm start --at-logon       # and at every logon (Windows); --not-at-logon ends that
workfarm stop                   # refuses to stop the runner while it runs jobs, unless --force
```

`workfarm dispatcher` and `workfarm runner` run them in a terminal instead.

While the dispatcher runs, `workfarm run` queues with it:

```sh
workfarm run -- powershell -File tools/validate.ps1   # listed in workfarm.toml: any machine that fits
workfarm run --host illumia -- <command>              # pinned to one machine
workfarm run --resource gpu -- <any command>          # not listed: runs here, in this folder
workfarm queue                                        # machines, running and waiting jobs, and what each waits for
workfarm move 6af71e illumia                          # send a waiting job elsewhere; `any` gives the choice back
workfarm priority 6af71e 1
workfarm pause illumia
workfarm ui                                           # the same in a browser, live
```

### How it chooses

A job goes to the machine expected to finish it first: the wait for a place there, plus sending the files, plus the work divided by the machine's speed. If the faster machine is busy but will still be done sooner, the job waits for it. `workfarm run` prints the comparison, and the queue and the page show it while a job waits.

- **Work** is the median time of the command's last successful runs, once there are three. Until then it is the job's size, on the dispatcher's machine: `tiny` (1 min), `small` (5), `medium` (20), `large` (60) or `very-large` (180). `--size` counts for one run, whatever earlier runs took. A job with neither starts wherever it is free, and never waits for a better machine.
- **Speed** is measured from commands that ran on both machines. Until there is one, the number of cores decides.
- **Room**: `cores` and `ram_gb` must fit beside the other jobs and what the machine is doing otherwise. A quarter of the dispatcher's own machine stays free for you. After 30 minutes a job no longer waits for other programs to finish, and one sent to a machine with `--host` never does. A job without `cores` never waits for room, but counts as slower on a busy machine.

```toml
[[allow]]
name = "unity-nogpu"
command = ["powershell", "-File", "tools/validate.ps1", "*"]
size = "large"
cores = 6
ram_gb = 10
rerun = true          # again, once, if its machine loses it

[[allow]]
name = "benchmark"
command = ["powershell", "-File", "tools/bench.ps1"]
pin = "aurora"        # always this machine, unless --host names another
exclusive = true      # nothing else runs there meanwhile
```

workfarm before 0.7 refuses a `workfarm.toml` with these keys, so update every machine first.

- A lock is released only when the machine says the job ended. A worker that drops off the network keeps its jobs and their locks until it is back.
- If the dispatcher stops, running jobs go on and the queue is kept. Nothing new starts until it is back and each machine has said what it runs.
- If a runner stops, its jobs are lost, are shown as lost, and free their locks when the runner is back.
- A job runs with the project's files as they are when it starts, not when it was queued.
- `run --direct` goes around the dispatcher. A worker takes jobs from it from protocol 2 on; an older one is shown as offline, with the reason.

Once every machine is on the dispatcher, workgate itself can go:

```sh
workfarm replace-workgate         # only while workgate's queue is empty
workfarm replace-workgate --undo  # only while the dispatcher's queue is empty
```

This puts a stand-in in the place of the `workgate` program and keeps the real one beside it as `workgate-original`. The stand-in takes the same arguments and sends the work to the dispatcher, so scripts that call `workgate run` need no change: the command runs on this machine, in the same folder, with the resources it names; output, error output and exit code come back as before; and it is stopped when the script is interrupted, or within about a minute when the script is killed. If the dispatcher is not running, the stand-in waits for it. Two differences: the command gets no console input, and it runs under the runner, not under the script.

The dispatcher answers only on this machine, to programs that can read its token in your data folder. It closes its folder and the runner's to every account but yours and administrators', so a sandbox that runs as another account cannot queue jobs. A job on this machine gets the environment of the terminal that queued it; that is stored until the job ends and then removed, so a job that you rerun from the page gets the runner's environment instead. `workfarm ui` opens the dashboard with a link that works once. The page can cancel, move and rerun jobs that were submitted, but it cannot start a new command; every change made by hand is recorded.

## Commands

```text
Controller:
  workfarm pair [<address>[:port] | <name>] [--name <name>]
  workfarm discover           workers announcing themselves, paired or not
  workfarm hosts
  workfarm unpair <name>
  workfarm run [--host <name>|local|auto] [--detach] [--pull <path>]... -- <command> [args...]
  workfarm attach <job>       replay the log, follow it to the end, pull results
  workfarm logs <job>         print the log so far
  workfarm cancel <job>       stop a queued or running job
  workfarm jobs [--host <name>] [--limit <n>]
  workfarm results <job>      pull an ended job's results and log (lost jobs too)
  workfarm sync [--host <name>]  send the project's changes now
  workfarm watch [--idle <d>] [--stop | --status]
  workfarm prune [--host <name>] [--days <n>] [--yes]  remove working copies unused 30 days

Releases (controller):
  workfarm release keygen <key file>
  workfarm release build --version <x.y.z> [--launcher] [--os <os>] [--arch <arch>]
  workfarm release add [--kind daemon|launcher] [--version <x.y.z>] <binary>
  workfarm release list
  workfarm update [--host <name>]      offer releases now; show versions, staged, failures
  workfarm rollback --to <x.y.z> [--host <name>] [--reason <text>]

Worker:
  workfarm install --release-key <file>.pub [--workgate <path>] [--stay-awake]
  workfarm release trust <file>.pub
  workfarm daemon [--listen <addr>] [--workgate <path>] [--stay-awake] [--no-announce]
  workfarm pending [--open [<duration>]]
  workfarm approve <code> | workfarm reject <code>
  workfarm unpair --controller <id>

Either:
  workfarm id | workfarm version
```

Discovery is mDNS/DNS-SD: each daemon announces `_workfarm._tcp` with a TXT record of its id (certificate fingerprint), version, protocol range, OS, cores, RAM, free disk, GPU, Unity editor versions, C++ toolchains and queue length. It only says where a daemon is and what it has. Trust still comes from pairing alone: every connection checks the pinned certificate, so a forged announcement leads nowhere. When a paired worker's saved address stops answering, the controller looks for its certificate on the network and saves the new address. The daemon needs UDP 5353 open to be found. Where multicast does not reach (other subnets, VPNs, Wi-Fi with client isolation), pair by address.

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

[[allow]]
name      = "unity-gpu"
command   = ["powershell", "-File", "tools/validate.ps1", "-Scope", "Unity", "-UnityPart", "Gpu", "*"]
resources = ["gpu"]
[allow.requires]
unity         = "project"                # or "6000.7.1f1", or a prefix such as "6000.7"
unity_modules = []                       # windows-mono, windows-il2cpp, linux-mono, linux-il2cpp, ...
toolchains    = []                       # msvc, windows-sdk
gpu           = true
min_ram_gb    = 16
```

- **File set.** In a git work tree: tracked files plus untracked files that are not ignored, uncommitted changes included. Without git: `[files].include` (default everything) minus `exclude`. Secret files (`.env*`, `*.pfx`, `*.pem`, `*.key`, `id_*`, `credentials*.json`, `.claude/settings.local.json`) never leave the controller.
- **Preserve.** Folders the worker keeps between runs (build output, Unity Library). They never enter a snapshot, materializing never touches them, and a run refuses to start if the file set includes one.
- **Allowlist.** A command must match an entry: fixed arguments equal, and a final `"*"` takes any further arguments. Arguments are passed as a list, never through a shell. An allowed command must not take workgate locks itself; the daemon already holds them.
- **Requirements.** `requires` is checked by `--host auto` and again by the worker, which refuses a job it cannot run and names what it lacks. `unity = "project"` means the editor `ProjectSettings/ProjectVersion.txt` names. A worker finds its Unity Hub editors (and the modules each has, from its build-target folders), whether a Unity licence is activated for the user it runs as, MSVC through vswhere, and the Windows SDK; `workfarm discover` shows the editors.
- **Prepare.** The hook and the command see `WORKFARM=1`, `WORKFARM_JOB` (the job id) and `WORKFARM_ALLOW` (the entry's name), so a hook can check what only some entries need, such as asset packs a Unity job imports.
- **Files a job changed.** After the command, the worker checks the snapshot's files against what it wrote. A job that edited or deleted one (a player build rewriting `ProjectSettings`, say) is told so in its log, and the next run restores those files, so nothing a job did to the snapshot reaches the next one. Preserved folders and files outside the snapshot are the job's to keep.
- **Results** from `pull` (and `--pull`) land in `.workfarm/results/<host>/<job>/`, never in the project's own artifact folders.

## How a run works

1. The controller hashes the file set (a cache keyed by size and mtime skips unchanged files), asks the worker which blobs it lacks, and streams only those, zstd-compressed, into the worker's content-addressed store.
2. The daemon checks the command against the snapshot's `workfarm.toml` and starts `workgate run <working-copy-slug>[,resources] -- workfarm exec <job>`. The job waits in the worker's normal queue.
3. Inside the hold, `workfarm exec` brings the working copy to the snapshot: unchanged files are left untouched (mtime included), changed files are written through a temporary name, files a previous snapshot held are deleted, files a job changed are restored, and files workfarm never wrote are never deleted. Files outside the file set, such as purchased asset packs that git ignores, are copied to the worker once by hand and stay. Then it runs the prepare hook and the command, and hashes the pull paths into the store before the hold ends.
4. Output streams back live; the outputs come back through the controller's own store, so only blobs it lacks travel.

While a job runs, the daemon blocks idle sleep on Windows. The display can still turn off. With `--stay-awake`, it blocks idle sleep for as long as it runs on AC power, so a worker whose daemon starts at logon is reachable whenever its user is logged in and sleeps normally otherwise.

If the daemon itself stops (sign-out, reboot, crash), the jobs it was running end with it: workgate's Job Object takes the command down and the queue frees the working copy. When the daemon starts again it marks them `lost`; their logs end where the worker stopped, and `workfarm results` still fetches them. Resubmit a lost job.

## Self-update

A worker runs `workfarm-launcher`, a small program at a fixed path that starts the daemon from `%LOCALAPPDATA%\Programs\workfarm\workfarm.exe`, keeps it running, and swaps versions. It has no workfarm protocol in it, so it rarely changes.

1. **Release.** `workfarm release build --version 0.5.0` builds the daemon and signs a manifest (kind, version, protocol range, platform, SHA-256, size) with an ECDSA P-256 release key, separate from every pairing certificate. Releases live in the controller's `releases\` folder.
2. **Offer.** Whenever the controller connects to a worker that runs an older version, it offers the release. The daemon checks the signature against the release key it was installed with, refuses anything not newer, for another platform, or marked bad, and takes the binary into `versions\<version>\`, checking hash and size.
3. **Drain.** At the first idle moment (no job running or queued, none submitted for 30 seconds), or after 6 hours at the latest, the daemon stops taking jobs and waits for running ones to end. A submission meanwhile gets `updating`, and `workfarm run` waits and resubmits. Background sync goes on.
4. **Swap and health check.** The launcher stops the daemon, copies the new version over the fixed path (firewall rules name it), and starts it. It must say hello with the right version, report ready, and accept on its port within 30 seconds, and keep running for 2 minutes.
5. **Rollback.** Otherwise the launcher puts the previous version back, marks the new one bad so it is never retried, and the daemon tells the next controller that connects why the update failed. The last two versions stay on disk.

Going back on purpose is `workfarm rollback --to <version>`: a signed instruction, valid for an hour and for one worker, that marks the version it leaves as bad. A launcher release (`release build --launcher`) is applied by the rename trick: the running launcher becomes `.old`, the new one starts through the logon task and takes over, and if it does not within a minute the old one goes back.

The launcher holds the machine awake (no idle sleep) from the moment it stops a daemon until the next one is healthy, and through a hand-over to a newer launcher, so a restart never lets the worker fall asleep. With `--stay-awake` it also holds it awake on AC power the whole time.

The Handshake and Update calls are frozen: future daemons keep accepting them unchanged, so an old daemon can always be brought to the newest release, even when it shares no other protocol version with the controller.

The release key decides who can publish: whoever can sign with it can run code on every worker that trusts it. `workfarm release keygen --store` creates it in the Windows key store (CNG), where it cannot be exported and Windows asks for confirmation in a dialog every time it signs. An agent session can build a release; only a person at the controller publishes one. Its public half goes to `%LOCALAPPDATA%\workfarm\controller\release.pub`, for `workfarm install --release-key` or `workfarm release trust` on each worker. `release build`, `add` and `rollback` use that key unless `--key` (or `WORKFARM_RELEASE_KEY`) names another: `store:<name>`, or a key file from `release keygen <file>`, which suits tests and unattended setups and must stay off workers and out of repositories.

Signatures are plain ECDSA P-256 whichever way the key is kept, so workers on any system verify them alike. Only the signing side depends on the key store, behind one small interface; the macOS Keychain or a Linux TPM could be added there later.

## Security

Discovery only says where a daemon is; trust comes only from pairing. Both sides pin each other's self-signed certificate, and every connection is mutual TLS 1.3 against the pins. An unknown controller is dropped during the TLS handshake unless the worker's pairing window is open: while no controller is paired yet, or for 15 minutes after `workfarm pending --open`. Even then it can only request pairing; a person at the worker approves the code, which covers both certificates, so a machine in the middle shows a different code.

The allowlist guards against mistakes, not against a paired controller: it travels in the snapshot. Pair only controllers you trust to run code on the worker. The daemon runs as the logged-in user and writes only inside its data folder.

## Data

`%LOCALAPPDATA%\workfarm` (or `$WORKFARM_HOME`):

- `controller\` identity, `hosts.toml` (paired workers, also the manual host list), hash cache, store.
- `daemon\` identity, `controllers.json`, pending requests, `release.pub`, store, `work\<controller>\<slug>\` working copies (with `.wfstate` and `.wfsource` beside each; `workfarm prune` lists those unused for 30 days, and removes them once you confirm, never one a job holds), `jobs\<id>\` logs and results.
- `launcher\state.json` active and previous versions, bad versions, the last failed update; `launcher.log`, `daemon.log`.

Programs: `%LOCALAPPDATA%\Programs\workfarm\` holds `workfarm.exe` (the running daemon), `workfarm-launcher.exe` and `versions\`.

## Building

```sh
go build ./cmd/workfarm ./cmd/workfarm-launcher
go test ./...
```

`go generate ./internal/wfpb` regenerates the protocol code (needs `protoc`, `protoc-gen-go` and `protoc-gen-go-grpc`).

## License

MIT
