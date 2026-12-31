# DESIGN.md — plugin-podman: the driver word `podman`

The umbrella `DESIGN.md` holds the laws and the rules general to every word. This file holds the design of the
driver word `podman` of the subsystem `pod`, which this repository serves. Its rules have ids of their own,
`D-PODMAN-<n>`. charly does not carry this plugin, so it runs no `pod` deployment with it; the local document's
`driver:` names `podman` by default for `pod` deployments, for which charly carries no driver.

**D-PODMAN-1 The driver `podman` drives the podman command of the account charly runs as.** It serves the
methods of the subsystem `pod` — `transition`, `status`, `venue`, `log`, `copy`, `console`, `admit`, `realize`
and `activate` — and reads its row of the driver table for its tool and the accesses it serves. It acts only on
the deployment's container: the one named as the deployment with each dot written `--` (`web.proxy` is
`web--proxy`), that carries the label `charly.deployment=<deployment>`. A container that carries the name but
not the label is refused, and every other container is left alone. It runs `/usr/bin/podman` as the user that
charly runs as, and asks core where the account's places are, so a moved data folder moves podman's store with
it. When the deployment is not realized, every call except `status`, `admit`, `realize` and a transition
answers `not_found`.

**D-PODMAN-2 `realize` brings a deployment to life from its image.** It first checks every part of the input
that can be checked without an effect: the artifact is an OCI image layout of one image, whose config carries
the image's user and whose labels carry its stack's mount points, endpoints and service `stop_timeout`; `admit`
runs that check and answers the revision. The driver then pulls the image, resolves the image's user and
creates the deployment's container from it and starts it. The container is created with a terminal, so its
log is one stream: what the process writes to stderr is in it; a container created without a terminal has none
until it is deployed again. A container the deployment had is ended and removed first; its volumes keep what
they hold. The new container gets those volumes, the deployment's environment values and secrets, and the
container networks that the deployment provides to others or is bound to; it reaches the internet when its
host does, with bound networks or none. A nested deployment is refused before any change (`unmet`), and an
input with no image or with an artifact that is not one image is refused (`invalid`, `unavailable`). The
revision is the digest of the realization input, so the same input has the same revision and another input
another.

**D-PODMAN-3 Volumes are the ones core realized, each at its mount point.** A `mount:` entry's `path` names
the mount point and, where it names none, the image's declared mount point for that name is used; the path is
absolute or begins with `~/`, and one that is neither, or whose path or source holds a comma, is `invalid`. The mount is
read-only where the entry says `writable: false` or, with the entry silent, where the image declares it not
writable. A mount whose engine volume podman does not have is `unmet`: podman makes a missing volume, which no
driver may.

**D-PODMAN-4 A rootless container maps the image's user to the host user charly runs as.** A program that runs
as the image's user then acts on the host as that user, so each of the two can change the files the other
writes to a volume. Where charly runs as root, the driver maps no user. The image's user and group names are
looked up in the image's own `/etc/passwd` and `/etc/group`; numeric user and group ids need no lookup,
except that a numeric user other than 0 with no group is looked up for its gid, and the home only for a `~/`
mount; a name that is not there is `invalid`.

**D-PODMAN-5 A published port is reached on the host at the address and port core chose.** Each `publish`
entry names an endpoint of the image; inside the container the port is that endpoint's port, with its transport
(`tcp` where the endpoint names none). Two entries that give the same address, host port, guest port and
transport are one publication; entries that differ in any of them are two. A publish key naming no endpoint,
or an entry without one address and host port, is `invalid`. A published host
port another program of the host holds fails the deployment.

**D-PODMAN-6 The driver applies the bound types its row lists: `env`, `secret` and `network`.** Environment
values stand on podman's command line, never in podman's own environment, where a name such as
`XDG_RUNTIME_DIR` would move podman; an environment binding without a text value is `invalid`. For each bound
secret the driver puts its value into podman's secret store under a name of its own and removes it with the
container; the deployment's software and steps receive it as the environment variable its name gives, in upper
case with each `-` written `_` (`openai-key` is `OPENAI_KEY`). A network the node provides is created with the
label `charly.deployment=<identity>` when the node is realized and removed when the node provides it no more,
and no other container may still be on it; a bound network podman does not have, or a network the node provides
that another deployment owns, is `unmet`.

**D-PODMAN-7 The driver records `#Record` of a deployment it realized in the state root**: the `revision`,
whether it is only `admitted`, the `stop_timeout` (the longest `stop_timeout` of the stack's services, or none
where no service states one), and the `isolation` its driver granted, which no method writes while it serves
no `grant`. `activate` clears `admitted`; a revision other than the recorded one is `conflict`. `status` reports the active revision, or the admitted one while it is not
yet active, and the state: `running`, `paused`, `stopped` (with the exit code as the message where the
container exited non-zero), `failed` (with podman's status as the message) or `absent`. `log` hands on what the
container wrote, and with `follow` what it writes.

**D-PODMAN-8 A transition reaches `running`, `stopped` or `absent`; any other target is `invalid`, answered
before the container is looked at, and a target the container is in already is reached.** `running` starts a stopped container, or unpauses a paused
one. `stopped` first asks the programs in the container to end and waits for the recorded `stop_timeout`, or
`90s` where none is recorded, in the whole seconds podman takes; what still runs then is ended by force, and
the call says so. A container that does not run has nothing to end. A stopped deployment keeps its filesystem.
`absent` ends the container and removes it; a deployment with no container is still cleaned up. The container is created with restart `no`: no engine starts a deployment by itself.

**D-PODMAN-9 `venue`, `copy` and `console` answer the container's place and its streams.** `venue` answers the
container venue — the driver `podman`, the container's name, the namespace `default` and the recorded isolation
where there is one — with the accesses of the driver row, without `exec` under `isolation: microvm`. `copy`
unpacks the caller's archive in a directory of the deployment (`into`), or answers a file or directory of it
(`from`, the one top entry of the archive) as an archive; it does not start a stopped container and leaves it
stopped, it changes nothing but the files, what is not there is `not_found`, and an archive that breaks off is
`unavailable`. `console` holds the caller's terminal on the container's console, the main process of the
container, so what can be typed depends on it; when the process ends the call ends, and the caller leaves by
ending its call, which the `charly console` command does at the key it names when it begins (`Ctrl-]`): that
ends the attached client alone, and the deployment runs on. A container that does not run has no console
(`unavailable`).

**D-PODMAN-10 A failure of a podman command answers `unavailable` and names what podman said where the
command's error text is read.** A call that is
cancelled or whose deadline passes ends with that error; an error that is a call error carries the deployment
the call is about.

## Shapes

`schema/record.cue` holds `#Record`; the Go types generated from it stand in `params/cue_types_gen.go`, and
`params/params_test.go` holds the two together.
