# FUTO Notes server

Self-hosted encrypted sync for FUTO Notes. Your notes are encrypted on your
device before they are uploaded, so this server stores opaque encrypted blobs
and never sees their contents. It is single-user: one sync password, one vault,
no accounts to manage. New installs need no database server, only a directory on
disk.

## Install with one command

```bash
curl -fsSL https://notes.futo.tech/install-server.sh | sh
```

The script checks that Docker and the Compose v2 plugin are present, writes a
private `.env` and a `docker-compose.yml` into `~/futo-notes`, and starts the
server. It then waits for the server to report healthy and prints the URL to
paste into the app.

It asks you for three things: the install directory (`~/futo-notes` by
default), the port to expose (3005 by default), and the sync password you will
enter in the app. Set `FUTO_NOTES_PASSWORD`, `FUTO_NOTES_DIR`,
`FUTO_NOTES_PORT`, or `FUTO_NOTES_DATA_DIR` in the environment to skip the
prompts and run it unattended.

## Install with Docker Compose by hand

Download the compose file and the example environment file, fill in the
password, and start the server:

```bash
mkdir -p ~/futo-notes && cd ~/futo-notes
curl -fsSLO https://gitlab.futo.org/futo-notes/futo-notes-server/-/raw/main/docker-compose.production.yml
curl -fsSL https://gitlab.futo.org/futo-notes/futo-notes-server/-/raw/main/.env.production.example -o .env
chmod 600 .env
$EDITOR .env
docker compose -f docker-compose.production.yml up -d
curl --fail http://localhost:3005/health
```

`.env` needs at least a sync password, and an absolute data directory if you do
not want it beside the compose file:

```dotenv
FUTO_NOTES_PASSWORD=replace-with-your-sync-password
FUTO_NOTES_DATA_DIR=/absolute/path/to/futo-notes-data
```

SQLite metadata and encrypted blobs both live under `FUTO_NOTES_DATA_DIR`.

## Run a release binary instead

Download a binary for your platform from the
[package registry](https://gitlab.futo.org/futo-notes/futo-notes-server/-/packages).
Each release tag publishes Linux amd64/arm64/armv6, macOS amd64/arm64, and
Windows amd64 binaries plus a SHA-256 checksum file.

New installs do not need a database server or `DATABASE_URL`. Set one password
variable and an absolute `BLOB_DIR`; SQLite defaults to `./data/notes.db`:

```bash
FUTO_NOTES_PASSWORD='sync password' \
BLOB_DIR='/srv/futo-notes/blobs' \
PORT=3005 \
./futo-notes-server
```

Run the process from a stable working directory, or explicitly set an absolute
SQLite URL such as `DATABASE_URL=sqlite:/srv/futo-notes/notes.db`.

As a safety check, the server refuses to create a new SQLite file when
`BLOB_DIR` already contains blob files; this usually means an existing install
lost its `DATABASE_URL`. Recover the intended configuration instead of syncing
against an empty vault. `ALLOW_FRESH_DATABASE=true` is available only for an
intentional fresh database beside pre-existing blob files.

To keep it running, put the configuration in `/etc/futo-notes-server.env`
(mode 600, owned by root) and install a unit at
`/etc/systemd/system/futo-notes-server.service`:

```ini
[Unit]
Description=FUTO Notes sync server
After=network-online.target
Wants=network-online.target

[Service]
User=futo-notes
Group=futo-notes
EnvironmentFile=/etc/futo-notes-server.env
WorkingDirectory=/srv/futo-notes
ExecStart=/usr/local/bin/futo-notes-server
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

Create the user and directory first, then enable it:

```bash
sudo useradd --system --home /srv/futo-notes --shell /usr/sbin/nologin futo-notes
sudo install -d -o futo-notes -g futo-notes /srv/futo-notes
sudo systemctl enable --now futo-notes-server
```

### Single-board computers and other small devices

The server runs well on low-power Linux hardware, such as a Raspberry Pi, an
Orange Pi, an old thin client or a home NAS. Use a release binary there, not
Docker: Docker uses memory a small board can't spare, and the image only covers
amd64 and arm64. Run `uname -m` on the device to pick the file:

| `uname -m`         | Download      | Examples                                             |
| ------------------ | ------------- | ---------------------------------------------------- |
| `x86_64`           | `linux_amd64` | Thin clients, mini PCs, most NAS boxes               |
| `aarch64`          | `linux_arm64` | Pi Zero 2 W, Pi 3/4/5 and most boards on a 64-bit OS |
| `armv6l`, `armv7l` | `linux_armv6` | Original Pi Zero, Pi 1, any board on a 32-bit ARM OS |

Then follow the steps above. If the data directory lives on an SD card, back it
up regularly: the server writes on every change, and SD cards wear out.

## Logs

The server logs one JSON object per line to stderr (`docker compose logs` or
`journalctl -u futo-notes-server`). Two optional variables change that, in
`.env` or the service environment:

- `LOG_LEVEL`: `trace`, `debug`, `info` (default), `warn`, `error`, `fatal`,
  `panic`, or `disabled` (`silent` also works). Any other value logs a
  warning and falls back to `info`.
- `LOG_FORMAT`: `pretty` (default), human-readable lines, or `json` for one
  JSON object per line. The server refuses to start if it holds any other value.

## Connect the app

In FUTO Notes, go to Settings, then Self-hosted sync, and set the Server URL to
your server, for example `http://192.168.1.10:3005`. Sign in with the sync
password from your `.env`. The Android and iOS apps accept plain `http://` URLs,
so a server on your own network needs no certificate.

## HTTPS for remote access

The server speaks plain HTTP. To reach it from outside your own network, put a
TLS reverse proxy in front of it. Two easy options:

- [Tailscale Funnel](https://tailscale.com/kb/1223/funnel) publishes the server
  on a `*.ts.net` hostname with a certificate, without opening a port on your
  router.
- [Caddy](https://caddyserver.com) gets a certificate itself. The whole
  Caddyfile is three lines:

  ```caddyfile
  notes.example.com {
      reverse_proxy localhost:3005
  }
  ```

The login and invite-redeem endpoints are rate-limited to 10 attempts per
minute per client address, and the device list shows the address each device
and agent connected from. Behind a reverse proxy the server sees only the
proxy's address, so every client shares one bucket and shows the proxy's
address, until you tell it which proxies to believe:

```bash
TRUSTED_PROXIES=172.16.0.0/12   # in .env: IP addresses or CIDR ranges, comma-separated
```

When a request arrives from one of those addresses, the server reads
`X-Forwarded-For` from the right, skips every address in `TRUSTED_PROXIES`, and
takes the first one that is not as the client. Entries further left are never
believed, since anyone can send them. Caddy and nginx append the address they
received the request from, which is all this needs. Set it to the address the
server sees your proxy at: `127.0.0.1` for a proxy on the same host running the
binary; with Docker Compose, the Docker network's range (often
`172.16.0.0/12`). By default nothing is trusted and the header is ignored, which
is right when nothing sits in front of the server: a trusted range a client can
connect from directly lets it choose its own address. `TRUST_PROXY`, the old
TypeScript server's on/off switch, is ignored with a warning, because believing
the header from anyone let any client pick its address and dodge the limit.

An agent pairing link (`/pair/<token>#...`) carries a one-time token that
redeems the invite on its own. The server logs such paths as
`/pair/[redacted]`; if your reverse proxy keeps access logs, keep `/pair/`
paths out of them too.

## Updating

Updating keeps your notes: the server applies any database changes it needs
when it starts. The app shows the server's version under Settings, Sync, so you
can tell when an update is out.

With Docker Compose, from your install directory:

```bash
docker compose pull && docker compose up -d
```

If you installed by hand and kept the file named
`docker-compose.production.yml`, add `-f docker-compose.production.yml` to both
commands.

With a release binary, download the new file for your platform from the
[package registry](https://gitlab.futo.org/futo-notes/futo-notes-server/-/packages),
check it against the release's checksums file, replace the old binary with it
and restart the service. For example, for version `v1.2.3` on 64-bit ARM:

```bash
sha256sum --check --ignore-missing futo-notes-server_v1.2.3_checksums.txt
sudo install -m 755 futo-notes-server_v1.2.3_linux_arm64 /usr/local/bin/futo-notes-server
sudo systemctl restart futo-notes-server
```

## Back up

The data directory is the whole server. Stop the server, copy it, start again:

```bash
docker compose -f docker-compose.production.yml stop server
cp -a /absolute/path/to/futo-notes-data /absolute/path/to/futo-notes-data.backup
docker compose -f docker-compose.production.yml start server
```

Back up `.env` alongside it, since it holds your sync password.

## Existing Postgres installations

One command moves a Postgres install to SQLite; see
[Moving your server from Postgres to SQLite](docs/Postgres%20to%20SQLite%20migration.md).

---

Working on the server itself? See [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md).
