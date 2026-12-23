# raymontool-agent

Watch the disks of your other machines from one raymontool. Install the agent on
a Raspberry Pi, NAS or server and it shows up on raymontool's **systems** page
with its CPU, memory, temperature and network load, and with every disk's SMART
data, history and self-tests.

The agent has no web interface and opens no port: it connects to your raymontool
server, sends a report every 30 seconds and reads the disks once an hour.

## Before you start

- raymontool is running, and this machine can reach it on TCP ports **2222** and
  **2224** (see [Ports and firewall](#ports-and-firewall)).
- On raymontool, open **systems**, type a name for this machine and press
  **add system**. The dialog has the server address, public key and token, and
  the two ways below already filled in. Copy what you need **before** pressing
  the add button: the token is not shown again.

## Install with Docker

This is the easiest way: the image already contains `smartctl`.

1. On the machine, make a folder, for example `raymontool-agent`.
2. Copy the block from the **docker** tab of the dialog into
   `docker-compose.yml` in that folder. The file contains the token, so keep it
   to yourself (`chmod 600 docker-compose.yml`). The dialog fills in your
   values; it is the same file as this one, where you have to replace the three
   `YOUR-...` placeholders yourself:

   ```yaml
   services:
     raymontool-agent:
       image: ghcr.io/dannkenn/raymontool-agent:latest
       build: .
       container_name: raymontool-agent
       restart: unless-stopped
       network_mode: host
       cap_drop: [ALL]
       cap_add: [SYS_RAWIO, SYS_ADMIN, DAC_READ_SEARCH]
       device_cgroup_rules:
         - "b *:* rw"
         - "c *:* rw"
       security_opt:
         - no-new-privileges:true
       read_only: true
       tmpfs:
         - /tmp
       volumes:
         - /dev:/dev
         - /:/hostroot:ro,rslave
         - raymontool-agent-state:/state
       environment:
         RAYMON_SERVER: "http://YOUR-RAYMONTOOL-HOST:2222"
         RAYMON_PIN: "YOUR-SERVER-PUBLIC-KEY"
         RAYMON_TOKEN: "YOUR-SYSTEM-TOKEN"
         RAYMON_ROOT: /hostroot
       healthcheck:
         test: ["CMD", "/raymontool-agent", "-healthcheck"]
         interval: 30s
         timeout: 5s
         retries: 3
   volumes:
     raymontool-agent-state:
   ```

   From a checkout of the repository you can use
   [`docker-compose.agent.yml`](../docker-compose.agent.yml) instead: put
   `RAYMON_SERVER`, `RAYMON_PIN` and `RAYMON_TOKEN` in a `.env` file next to it
   and run `docker compose -f docker-compose.agent.yml up -d`.

3. Start it:

   ```sh
   docker compose up -d
   ```

The image is `ghcr.io/dannkenn/raymontool-agent`, for 64-bit PCs
(`amd64`) and 64-bit and 32-bit Raspberry Pis (`arm64`, `arm/v7`).

**Before the first release has published that image**, put the
`docker-compose.yml` into a copy of this `agent/` folder instead. `docker
compose up -d` then finds no image to download and builds it from the folder.

## Install without Docker (systemd)

For Linux machines with systemd, including Raspberry Pi OS.

1. Install `smartmontools`:

   ```sh
   sudo apt-get install smartmontools   # Debian, Ubuntu, Raspberry Pi OS
   sudo dnf install smartmontools       # Fedora
   sudo pacman -S smartmontools         # Arch
   ```

2. Get the agent, in one of two ways:

   - **From a release** (nothing to build): these commands download into one
     folder the program for your machine, `SHA256SUMS`, `install-agent.sh`,
     `uninstall-agent.sh` and `raymontool-agent.service`:

     ```sh
     mkdir -p raymontool-agent && cd raymontool-agent
     case $(uname -m) in x86_64) a=amd64 ;; aarch64) a=arm64 ;; armv7l|armv8l) a=armv7 ;; *) a=unsupported ;; esac
     for f in raymontool-agent-linux-$a SHA256SUMS install-agent.sh uninstall-agent.sh raymontool-agent.service; do
       curl -fLO https://github.com/DannKenn/raymontool/releases/latest/download/$f
     done
     chmod +x ./*.sh
     ```

     | Machine | `uname -m` | Program |
     | --- | --- | --- |
     | PC or x86 server | `x86_64` | `raymontool-agent-linux-amd64` |
     | Raspberry Pi 3, 4, 5, Zero 2 with a 64-bit system | `aarch64` | `raymontool-agent-linux-arm64` |
     | Raspberry Pi with a 32-bit system | `armv7l` | `raymontool-agent-linux-armv7` |

     The Raspberry Pi 1 and the first Zero (`armv6l`) are not supported.

   - **From source**: in a copy of this `agent/` folder run `./build.sh`. It uses
     Go, or Docker if there is no Go. You can also build on a faster computer and
     copy the whole folder, with `dist/`, to the machine.

3. In that folder run the command from the **binary** tab of the dialog, and
   paste the token when asked:

   ```sh
   sudo ./install-agent.sh http://your-raymontool:2222 <public key>
   ```

The installer sets up a `raymontool-agent` service that runs as its own user,
then checks that it started, that the server accepted its first report and that
it can read the disks. It tells you what to do if one of these fails.

## What you get

- **All disks** of the machine with the same history, logs, alerts and self-test
  buttons as the server's own.
- **Refresh now** on the system's page reads all its disks at once; the data
  arrives within a minute.
- **Free space** of the filesystems on each disk.
- **Self-test progress**, updated every 5 minutes while a test runs.
- **Nothing lost while the server is away**: readings waiting to be sent are
  kept, also across restarts and reboots (the newest 256, at most 16 MiB on
  disk).
- **Health check**: the Docker container turns `unhealthy` when no report has
  reached the server for 3 minutes.

## Upgrade

Docker:

```sh
docker compose pull
docker compose up -d
```

If you built the image from the folder, update the folder and run
`docker compose up -d --build`. To change from your own build to the released
image, run `docker compose pull` once.

systemd: get the new program (download it, or update the folder and run
`./build.sh`), then run the installer without arguments. It keeps the address,
public key and token:

```sh
sudo ./install-agent.sh
```

## Remove

Docker (`-v` also deletes the readings still waiting to be sent):

```sh
docker compose down -v
```

systemd (removes the service, program, user, token and waiting readings;
`smartmontools` stays):

```sh
sudo ./uninstall-agent.sh
```

Then delete the system on raymontool's **systems** page. That also deletes its
history and makes the token useless.

## Ports and firewall

| Port | On | Used for |
| --- | --- | --- |
| TCP 2222 | raymontool server | The agent fetches the server's certificate when it starts. |
| TCP 2224 | raymontool server | Reports (TLS). |

The agent machine needs no open port. If the server has a firewall, allow both
ports, for example `sudo ufw allow 2222/tcp` and `sudo ufw allow 2224/tcp`.

If you open raymontool through a reverse proxy, the agent is given the proxy's
`https://` address and still connects to port 2224 of that host name. That port
must reach raymontool directly; it cannot go through the HTTPS proxy.

## Troubleshooting

Look at the log first: `docker logs raymontool-agent`, or
`journalctl -u raymontool-agent`.

| What you see | What to do |
| --- | --- |
| `server not ready` | The address is wrong or port 2222 is blocked. Open the address in a browser from that machine. |
| `report not delivered` with `connection refused` or `timeout` | Port 2224 is blocked or not forwarded to raymontool. |
| `server certificate does not match RAYMON_PIN` | The public key belongs to another or a reinstalled server. Add the system again. |
| `server answered 401 Unauthorized` | The system was deleted or the token is wrong. Add the system again. |
| The system has **no disks** | SD cards and most virtual disks have no SMART data. Otherwise check `sudo smartctl --scan`, then `sudo smartctl -x /dev/sdX`. |
| A USB disk is missing | Some USB enclosures need a device type: choose it in raymontool under **settings**. |
| An NVMe self-test does nothing | NVMe self-tests need smartmontools 7.4 or newer. Debian 12 and Raspberry Pi OS bookworm ship 7.3; the Docker image has 7.4. |
| Disks behind a RAID controller are missing (Docker) | Replace the `cap_drop`, `cap_add` and `device_cgroup_rules` lines with `privileged: true`. |
| Docker says `/` is not a shared or slave mount | Remove `,rslave` from the `/:/hostroot` line. Restart the agent after mounting a new disk. |
| The system shows **offline** | The machine is off, or no report arrived recently: see the log. |

To run the health check of a systemd install by hand:

```sh
sudo RAYMON_STATE=/var/lib/raymontool-agent raymontool-agent -healthcheck && echo healthy
```

## Settings

The Docker block and the installer set these for you.

| Variable | Meaning |
| --- | --- |
| `RAYMON_SERVER` | raymontool's web address, e.g. `http://nas:2222`. |
| `RAYMON_PIN` | The server's public key from the add system dialog. |
| `RAYMON_TOKEN` | This system's token. |
| `RAYMON_ROOT` | Where the machine's root filesystem is visible (`/hostroot` in Docker, `/` otherwise). |
| `RAYMON_STATE` | Folder for readings waiting to be sent (`/state` in Docker; systemd provides it). |

## Security

- Reports go over TLS 1.3 with `SecP384r1MLKEM1024`; the server's ML-DSA-87
  certificate is checked against the public key in the agent's settings.
- Each system has its own token; deleting the system revokes it.
- The server can only ask for the `smartctl` actions raymontool's buttons offer.
- Reading SMART data needs raw disk access, which is powerful: treat the agent
  as trusted software. The Docker block does not use `privileged`, keeps only
  the capabilities it needs and mounts the machine's files read-only; the
  systemd service runs as its own user with the two capabilities `smartctl`
  needs.
- raymontool's web interface itself is plain HTTP: keep it on your home network
  or VPN.
