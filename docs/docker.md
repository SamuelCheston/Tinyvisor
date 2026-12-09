# Run Tinyvisor with Docker and Tini

From the repository root, build the image and start a container:

```sh
docker build -t tinyvisor .
docker run -d --name tinyvisor --restart unless-stopped \
  -p 127.0.0.1:7891:7891 \
  -v tinyvisor-data:/data \
  tinyvisor
```

Open `http://localhost:7891` and get the initial pairing PIN with `docker logs tinyvisor`. The example publishes the port on the Docker host’s loopback interface. The `tinyvisor-data` volume keeps `config.json`, `scripts.json`, generated scripts, and logs across container replacements. Keep the volume when upgrading the image.

The image starts Tini as PID 1, and Tini starts Tinyvisor with `-container`. This mode disables the terminal UI and closes tmux sessions when Tini forwards a stop signal. Docker’s restart policy controls the container. Use `docker stop tinyvisor` and `docker start tinyvisor` to manage it.

Managed scripts run inside the container with Bash and tmux. Use container paths for their working directories, such as `/data`. Mount any project directories they need and add any required runtimes to a derived image. The image runs as UID and GID `10001`, so it needs access to any bind-mounted directories.

Stopping or restarting the container ends its tmux sessions and managed processes. Scripts with **Auto Start** enabled start again when Tinyvisor comes up. Use Tinyvisor’s script stop action first for workloads that need time to exit cleanly.
