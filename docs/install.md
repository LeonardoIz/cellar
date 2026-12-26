# Install and configure

Cellar is one container with one data volume. The image is built for `linux/amd64`.

## Docker Compose

This is the recommended setup for a server behind an HTTPS reverse proxy. Copy [`compose.yaml`](../deploy/compose.yaml) and [`.env.example`](../deploy/.env.example) to one directory, rename the second to `.env`, fill it in and start it:

```sh
docker compose up -d
```

Set at least `CELLAR_PUBLIC_URL` and one [sign-in method](sign-in.md). Cellar creates its owner on the first start.

Keep `.env` private. Anyone who can inspect the container also sees its values. To read secrets from files instead, such as Docker secrets, use `CELLAR_PASSWORD_FILE` and `CELLAR_OIDC_CLIENT_SECRET_FILE`; the files must be readable by uid 1000.

## Reverse proxy

- Send the application hostname to port 8080 and, if you enable [artifact links](artifacts.md), a second hostname to port 8081.
- Forward the original `Host` header and WebSocket upgrades.
- Do not put the proxy's own sign-in in front of `/mcp`, `/oauth/` or `/.well-known/`. MCP clients cannot pass it. Cellar authenticates every request that reads or changes data.
- Keep `/g/` and `/upload/` paths out of access logs. Those addresses are temporary credentials.

A Caddy example:

```caddyfile
cellar.example.org {
	reverse_proxy 127.0.0.1:8080
}
artifacts.example.org {
	reverse_proxy 127.0.0.1:8081
}
```

## Configuration

Everything is an environment variable. [`compose.yaml`](../deploy/compose.yaml) passes the common ones; add any other to its `environment`.

| Variable | Default in the image | Meaning |
| --- | --- | --- |
| `CELLAR_PUBLIC_URL` | unset | Origin of the web view as the browser sees it, without a path. Needed by password sign-in, SSO, MCP sign-in, upload links and artifact links. `https`, or `http` on a loopback host |
| `CELLAR_USERNAME`, `CELLAR_PASSWORD` | unset | [Password sign-in](sign-in.md#username-and-password). `CELLAR_PASSWORD_FILE` reads the password from a file |
| `CELLAR_OIDC_*` | unset | [SSO](sign-in.md#sso-with-openid-connect) |
| `CELLAR_ARTIFACT_PUBLIC_URL` | unset | Origin of the [artifact listener](artifacts.md), on a different hostname. Setting it enables the listener |
| `CELLAR_ARTIFACT_MAX_BYTES` | `67108864` | Largest artifact revision, in bytes (64 MiB) |
| `CELLAR_ADDR` | `:8080` | Listen address of the application |
| `CELLAR_ARTIFACT_ADDR` | `:8081` | Listen address of the artifact listener |
| `CELLAR_DATA_DIR` | `/data` | Data directory |

An invalid or partial configuration stops the server with an error before it opens the data. [Semantic search](semantic-search.md) has no variables: set it up in **Settings**, **Search**.

## The container

The server runs as uid 1000 with no capabilities, under the [ct](https://github.com/LeonardoIz/ct-base) supervisor, which restarts it on failure and reports the container healthy once `/health` answers. It works with a read-only root file system. The image declares `/data`, `/backup` and `/bundles` as empty directories owned by that user, so new named volumes need no `chown`.

## Update

A new version can change the database when it starts, and an older version then refuses to open it. Before changing it, Cellar keeps a copy in `/data/cellar-before-upgrade.db` for 30 days, and does not start if it cannot. The copy still holds what you delete in that time, has no artifact files and is lost with the volume, so it does not replace a backup.

1. Read the [changelog](../CHANGELOG.md).
2. [Make a backup](backup.md#back-up).
3. Change the version in `CELLAR_IMAGE`, then run `docker compose pull` and `docker compose up -d`.

To go back, [restore](backup.md#restore) that backup with the version that made it.

The tag `latest` follows stable releases. A version number such as `0.4.1` never changes, so prefer it.

## Without a password or SSO

Without a sign-in method, a new installation has no owner and rejects every request. Create one and note its token, which is printed once:

```sh
docker exec cellar ct run cellar -- cellar bootstrap
```

Enter the token on the sign-in page, or send it as a bearer token. If you lose it, `cellar bootstrap -rotate` replaces it.
