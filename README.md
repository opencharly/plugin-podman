# plugin-podman

The plugin of the driver word `podman`, the default driver of charly's `pod` deployments.

## What it provides

- `driver:podman` — the pod driver: it moves a deployment's container between running, stopped and absent, says its
  status, says where a command for it runs, and hands on its log. It does not create a deployment yet: `realize`
  waits for charly to hand a built image over (opencharly/charly#1772).

The driver acts only on a container that carries the label `charly.deployment` with the deployment's name. It runs
`/usr/bin/podman` as your account, against your own podman store.

## Use it

It is the driver of a `pod` deployment on every machine whose own settings, the local document
`~/.config/charly/charly.yml`, name no other one.

Full reference: https://opencharly.ai

## OpenCharly

- Documentation: https://opencharly.ai
- Development happens in the [opencharly/opencharly](https://github.com/opencharly/opencharly) umbrella: its README is the development setup, its `AGENTS.md` is the rulebook.
- Issues: file them in this repository, through the org issue form.
