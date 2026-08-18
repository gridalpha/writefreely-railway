# writefreely-railway

Deployment image for [WriteFreely](https://writefreely.org) on
[Railway](https://railway.com) — a clean, Markdown-based publishing platform
with ActivityPub federation.

## Why this repo exists

WriteFreely has no environment-variable configuration. It reads `config.ini`,
and its own Admin → Settings page writes that file back at runtime. It also
needs four 32-byte encryption keys that must stay identical across restarts,
and its schema and first administrator are created by CLI subcommands. None of
that is expressible as Railway variables, so the image ships a small helper,
`wfctl`, that does it at boot.

The image is built from WriteFreely's source at the release tag rather than
from a published image: `ghcr.io/writefreely/writefreely:latest` tracks the
`develop` branch, and `v0.17.2` — which fixes a critical flaw letting anyone
register on a closed instance with an invalid invite code — has no published
image at all, because its release build crashed inside QEMU arm64 emulation.

## What happens on boot

| Step | Detail |
|---|---|
| Volume | `/data` is created and handed to the unprivileged `writefreely` user |
| Keys | `email`, `cookies_auth`, `cookies_enc` and `csrf` are each derived by HMAC-SHA256 from `WRITEFREELY_KEYS_SECRET`, so every container computes the same bytes |
| Database | the application database and a user scoped to it alone are created from `MYSQL_ROOT_URL`; the app never connects as root |
| Config | `config.ini` is seeded on the first boot; afterwards only platform-owned keys (port, bind, database, public host, SMTP) are refreshed, so admin settings survive redeploys |
| Schema | `db init` on an empty database, `db migrate` otherwise, both with a bounded retry |
| Admin | `user create --admin` runs only while the user table is empty |

## Environment variables

### Required

| Variable | Notes |
|---|---|
| `PORT` | listen port |
| `WRITEFREELY_HOST` | full public URL, e.g. `https://blog.example.com` — every federation actor URL is built from it |
| `WRITEFREELY_KEYS_SECRET` | seeds every encryption key; changing it logs everyone out and makes stored subscriber addresses unreadable |
| `MYSQL_ROOT_URL` | `mysql://user:pass@host:port` for a MySQL 8+ server, used once per boot to provision the app's own database and user |
| `WRITEFREELY_ADMIN_USER` | first administrator, created only on an empty instance. WriteFreely reserves route-like names — `admin`, `administrator`, `api`, `me`, `read`, `new`, `user`, `post`, `tag` and ~70 others — and rejects them, so pick something else |
| `WRITEFREELY_ADMIN_PASS` | must not contain a colon: WriteFreely parses credentials as `user:password` |

### Optional

| Variable | Default | Notes |
|---|---|---|
| `WRITEFREELY_DB_NAME` | `writefreely` | |
| `WRITEFREELY_DB_USER` | `writefreely` | |
| `WRITEFREELY_DATA_DIR` | `/data` | volume mount point |
| `WRITEFREELY_BIND` | `0.0.0.0` | |
| `WRITEFREELY_SMTP_HOST` / `_PORT` / `_USER` / `_PASS` / `_STARTTLS` | — / `1025` / — / — / `false` | enables email subscriptions and password reset |
| `WRITEFREELY_MAILGUN_DOMAIN` / `WRITEFREELY_MAILGUN_KEY` | — | use Mailgun instead of SMTP |

These are read on the **first** boot only, because the Admin dashboard owns
them afterwards: `WRITEFREELY_SITE_NAME`, `WRITEFREELY_SITE_DESC`,
`WRITEFREELY_SINGLE_USER` (`false`), `WRITEFREELY_OPEN_REGISTRATION` (`false`),
`WRITEFREELY_USER_INVITES` (`admin`), `WRITEFREELY_MAX_BLOGS` (`10`),
`WRITEFREELY_FEDERATION` (`true`), `WRITEFREELY_PUBLIC_STATS` (`true`),
`WRITEFREELY_LOCAL_TIMELINE` (`true`), `WRITEFREELY_PRIVATE` (`false`),
`WRITEFREELY_UPDATE_CHECKS` (`true`), `WRITEFREELY_DEFAULT_VISIBILITY`
(`public`), `WRITEFREELY_THEME` (`write`).

## Building a different version

```
docker build --build-arg WRITEFREELY_VERSION=v0.17.2 -t writefreely-railway .
```

WriteFreely is AGPL-3.0; this repository only packages it.
