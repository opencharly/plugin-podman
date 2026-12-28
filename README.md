# plugin-podman

The plugin of the driver word `podman`. charly does not carry this plugin, so it runs no `pod` deployment with it.

## What it provides

- `driver:podman` — the driver of a `pod` deployment. For the deployment's container it can:
  - start it, stop it, or remove it (the states `running`, `stopped` and `absent`). A stop asks what runs to end and
    waits: the stop time recorded on the container, or `90s`. What still runs then it ends by force, and says so;
  - say its state;
  - name the container, so that charly runs commands in it;
  - show what it has written to its log.

It does not create the container: it serves no `realize`, so a deployment has a container only if something else made
it.

The driver acts only on the deployment's container: the one named as the deployment, with each dot written `--`
(`web.proxy` is `web--proxy`), that carries the label `charly.deployment=<deployment>`. It leaves every other
container alone. It runs `/usr/bin/podman` as the user that charly runs as, and asks charly where that user's folders
are: a moved data folder moves podman's store with it.

## With charly

charly carries no driver of this plugin, so no `pod` deployment runs on it. A machine's own settings, the local
document `~/.config/charly/charly.yml`, name the driver of its `pod` deployments. The default there is the word
`podman`, for which charly carries no driver.

Full reference: https://opencharly.ai

## OpenCharly

- Documentation: https://opencharly.ai
- Development happens in the [opencharly/opencharly](https://github.com/opencharly/opencharly) umbrella: its README is the development setup, its `AGENTS.md` is the rulebook.
- Issues: file them in this repository, through the org issue form.
