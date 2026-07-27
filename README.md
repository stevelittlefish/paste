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
current working directory. To use another config file without the script:

```sh
go run . -config /path/to/config.toml
```

The SQLite database is created automatically at the configured path.

## Docker

Build and run the server with a Docker-managed data volume:

```sh
docker compose up --build -d
```

The container listens at <http://127.0.0.1:3948>. Its SQLite database is kept
in the `paste-data` volume.

To keep both the configuration and database under `/srv/paste`, start with the
provided Compose override example:

```sh
sudo mkdir -p /srv/paste
sudo cp config.docker.toml /srv/paste/config.toml
sudo chown -R 10001:10001 /srv/paste

docker compose \
  -f docker-compose.yml \
  -f docker-compose.override.example.yml \
  up --build -d
```

Edit `/srv/paste/config.toml` and change the default password before starting
the service. Keep `address = "0.0.0.0:3948"` so the port is reachable through
Docker. The override mounts the whole directory rather than only `paste.db`
because SQLite also creates `paste.db-wal` and `paste.db-shm` beside it.

## Configuration

```toml
[server]
address = "127.0.0.1:3948"

[database]
path = "paste.db"

[auth]
password = "qwe123"
```

Put the service behind HTTPS before exposing it to a network. Change the
default password in any real deployment.

## Using paste

- Paste codes contain lowercase letters, numbers, and hyphens.
- Entering a code and pressing **Open** performs an exact lookup.
- Pressing **Open** with an empty code returns to the home page.
- Logged-in users can read and edit every paste.
- New and existing pastes are saved from the **Edit** tab.
- Pastes are private unless the **Public** checkbox is selected.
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
after changing frontend files.

## Licence

This project is released under the [WTFPL, Version 2](LICENCE).
