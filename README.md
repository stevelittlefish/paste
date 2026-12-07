# paste

A tiny, private-by-default paste app for moving text between computers.

It has a Go HTTP backend, SQLite storage, and a plain HTML/CSS/JavaScript
frontend. There are no frontend frameworks or build steps.

## Run

You need Go 1.24 or newer.

```sh
./run.sh
```

Then open <http://127.0.0.1:3948>. The password in the committed default
configuration is `qwe123`.

`run.sh` runs from the repository directory, so it works regardless of your
current working directory. The config and development database live together
under `data/`. The committed config listens on all network interfaces; change
its address to `127.0.0.1:3948` if paste should only be reachable from this
computer.

To use another config file without the script:

```sh
go run . -config /path/to/config.toml
```

The SQLite database is created automatically. Relative database paths are
resolved from the directory containing the config file.

## Docker

Build and run the server with the committed config and local `data/` directory:

```sh
docker compose up --build -d
```

Compose publishes port 3948 on the host, and the app is available at
<http://127.0.0.1:3948>. It mounts `./data` at `/data`, so it uses the same
`data/config.toml` and `data/paste.db` as a local development run. The default
Compose process runs as root so the bind mount works regardless of host
ownership; the container root filesystem is read-only and additional
privileges are disabled.

To make Docker-created database files belong to your host user instead, supply
your user and group IDs when starting Compose:

```sh
PUID="$(id -u)" PGID="$(id -g)" docker compose up --build -d
```

View logs or stop the service with:

```sh
docker compose logs -f
docker compose down
```

To keep both the configuration and database under `/srv/paste`, start with the
provided Compose override example:

```sh
sudo mkdir -p /srv/paste
sudo cp data/config.toml /srv/paste/config.toml
sudo chown -R "$(id -u):$(id -g)" /srv/paste

PUID="$(id -u)" PGID="$(id -g)" docker compose \
  -f docker-compose.yml \
  -f docker-compose.override.example.yml \
  up --build -d
```

Edit `/srv/paste/config.toml` and change the default password before starting
the service. The override mounts the whole directory rather than only
`paste.db` because SQLite also creates `paste.db-wal` and `paste.db-shm`
beside it.

## Production (paste.fig14.com)

paste.fig14.com runs on the Little Fish server lfs3. The server side (the
`paste` service, Caddy in front for HTTPS, the data folder) is in the
`lfs_hosting` repo; its README explains the whole setup.

To deploy, commit your changes, then:

```sh
./deploy.sh
```

It builds the image, tags it with the git commit, pushes it to AWS ECR
(`700629874624.dkr.ecr.eu-west-2.amazonaws.com/paste`), sets `PASTE_TAG` in
`/srv/hosting/.env` on lfs3 and restarts the container. It needs Docker, the
AWS CLI signed in as `steve-cli`, and the `lfs3` SSH alias.

On the server, the config and data are in `/srv/hosting/data/paste/` (owned by
uid 10001, the image's `paste` user). The real password is in
`config.toml` there, never in git.

## Configuration

The committed configuration is `data/config.toml`:

```toml
[server]
address = "0.0.0.0:3948"

[database]
path = "paste.db"

[auth]
password = "qwe123"
```

| Setting | Meaning |
| --- | --- |
| `server.address` | TCP address and port on which the HTTP server listens. |
| `server.secure_cookies` | `auto` (default), `always` or `never`. Controls the `Secure` attribute on the session cookie. |
| `database.path` | SQLite file path. Relative paths are resolved beside the config file. |
| `auth.password` | Global password used by every authenticated user. |

`auto` marks the session cookie `Secure` when the request arrived over TLS,
either directly or according to `X-Forwarded-Proto`. If paste sits behind an
HTTPS reverse proxy that does not set that header, use `always` so the
week-long session cookie is never sent over plaintext HTTP.

Docker requires the server to listen on `0.0.0.0:3948` so traffic forwarded
into the container can reach it. The Compose port mapping publishes port 3948
on every host interface by default; bind it to loopback as
`127.0.0.1:3948:3948` in `docker-compose.yml` if it should only be reachable
from the Docker host.

Change the default password in any real deployment and put the service behind
HTTPS before exposing it to a network.

Failed logins are capped at 10 per client address and 100 in total per 15
minutes, after which `/api/login` answers `429` with a `Retry-After` header.
The counters are held in memory and reset when the server restarts.

## Data and backups

The config, database, SQLite sidecar files, and the `attachments/` directory
all live in the selected data directory (`./data` by default or `/srv/paste`
with the example override). Attachment metadata is stored in SQLite; file
contents are stored under `attachments/`. Database and uploaded files are
ignored by Git.

For a simple consistent backup, stop the server and copy the whole data
directory:

```sh
docker compose down
cp -a data data.backup
```

Restore by replacing the data directory while the server is stopped. Do not
copy only `paste.db` while the server is running because recent writes may
still be in its WAL file.

## Using paste

- Paste codes contain lowercase letters, numbers, and hyphens.
- Entering a code and pressing **Open** performs an exact lookup.
- Pressing **Open** with an empty code returns to the home page.
- Logged-in users can read and edit every paste.
- New and existing pastes are saved from the **Edit** tab.
- Logged-in users can add any number of single-file rows in the **Edit** tab,
  then upload them together when saving. Each file may be up to 50 MiB, with
  up to 200 MiB in one save.
- JPEG, PNG, GIF, and WebP attachments appear as clickable thumbnails. Other
  attachments appear as download links.
- Existing attachments can be removed individually in the **Edit** tab.
- Pastes are private unless the **Public** checkbox is selected.
- **Delete** in the **Edit** tab removes the paste in the code box, after a
  confirmation, together with all attachment metadata and files. There is no
  undo and no recycle bin.
- Logged-out users can read only public pastes.
- A public paste can be shared at `/p/<paste-code>`.
- The home page shows the most recently updated paste visible to the user.
- Paste content is rendered as GitHub-flavoured Markdown, with URLs linked
  automatically and links opening in a new tab.

## Development

Run the test suite with:

```sh
go test ./...
```

The same unit tests run automatically in GitHub Actions for every push and
pull request.

The server embeds the files in `web/` into the Go binary. Restart the server
after changing frontend files. Only `web/static/` is published, at `/static/`;
`web/index.html` is a template rendered by the server and is never served as a
file.

The interface uses two vendored typefaces, Bricolage Grotesque and Space Mono,
stored as `woff2` subsets in `web/static/fonts/`. Both are licensed under the
SIL Open Font License 1.1. They are self-hosted deliberately: the app makes no
third-party requests, and the `Content-Security-Policy` header allows fonts
only from the app's own origin.

Useful container checks are:

```sh
docker compose config
docker build -t paste .
```

The image contains no configuration, so `docker run paste` on its own exits
with a "read config" error. Mount a directory holding `config.toml` at `/data`,
which is what `docker compose up` does.

## Licence

This project is released under the [WTFPL, Version 2](LICENCE).
