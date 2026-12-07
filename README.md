# workfarm

Run heavy jobs (Unity test suites and Unity player builds) on another computer on the LAN.

You run `workfarm` on your own machine (the controller). It ships the job's or project's files to a daemon on the worker and runs the job there under the worker's own [workgate](https://github.com/darchambault/workgate) queue. Live output and the exit code come back as if the job ran locally.

The daemon finds itself on the network, pairs once with mutual TLS, keeps a warm working copy per source folder, and updates itself from the controller with signed releases.

Status: design stage, not implemented yet.
