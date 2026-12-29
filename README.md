# plugin-podman

The plugin of the driver word `podman`. charly does not carry this plugin, so it runs no `pod` deployment with it.

## What it provides

- `driver:podman` — the driver of a `pod` deployment. It can:
  - create the deployment's container from its built image and start it. A container the deployment had is ended
    and removed first; its volumes keep what they hold. The new container gets those volumes, the deployment's
    environment values and secrets, and the container networks that the deployment provides to others or is bound
    to. With such networks or without, it reaches the internet when its host does. Where charly does not run as root,
    a program that runs as the image's user acts on the host as the user charly runs as, so each of the two can
    change the files that the other writes to a volume. Where charly runs as root, the driver maps no user;
  - start it, stop it, or remove it (the states `running`, `stopped` and `absent`). A stop asks the programs in the
    container to end, and waits for the longest `stop_timeout` of the image's services, or for `90s` where none
    states one. What still runs then it ends by force, and the command says so;
  - say its state;
  - name the container, so that charly runs commands in it;
  - show what it has written to its log;
  - copy files into it and out of it. For that it does not start a stopped container;
  - hold a terminal on its console (`charly console`), the main process of the container, so what you can type depends
    on it. Leave with Ctrl-], or end your call: that drops the terminal alone, and the
    deployment runs on.

The container is created with a terminal, so its log is one stream: what the process writes to stderr is in it. A
container created without a terminal has none until it is deployed again.

A port that a deployment publishes is reached on the host at the address and port charly chose for it; inside the
container it is the port of the endpoint of that name. A published port that another program of the host holds fails
the deployment.

A deployment written inside another is not realized yet: the driver refuses it before it changes anything. For each secret the driver puts the value in podman's secret store, and removes it
with the container.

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
