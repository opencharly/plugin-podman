# plugin-podman

The plugin of the driver word `podman`, the default driver of charly's `pod` deployments.

## What it provides

- `driver:podman` — the driver of a `pod` deployment. For the deployment's container it can:
  - start it, stop it, or remove it (the states `running`, `stopped` and `absent`). A stop asks what runs to end and
    waits `90s`; what still runs then it ends by force, and says so;
  - say its state;
  - name the container, so that charly runs commands in it;
  - show what it has written to its log.

It cannot create the container yet. That step, `realize`, waits for charly to hand the driver a built image
(opencharly/charly#1772), so a deployment has a container only if something else made it.

The driver acts only on the container named `charly-<deployment>` that carries the label
`charly.deployment=<deployment>`; it leaves every other container alone. It runs `/usr/bin/podman` as the user that
charly runs as, against that user's own podman store.

## Use it

It is the driver of a `pod` deployment on every machine whose own settings, the local document
`~/.config/charly/charly.yml`, name no other one.

Full reference: https://opencharly.ai

## OpenCharly

- Documentation: https://opencharly.ai
- Development happens in the [opencharly/opencharly](https://github.com/opencharly/opencharly) umbrella: its README is the development setup, its `AGENTS.md` is the rulebook.
- Issues: file them in this repository, through the org issue form.
