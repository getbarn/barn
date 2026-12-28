# Barn

Barn is a local web development environment manager for Linux and WSL2. It serves every Project at its own HTTPS domain, starts a Project's processes only when they're needed, and gives each git worktree its own isolated environment: its own domain, database, `.env` and setup run. That makes it a good fit for working on several branches at once, or for AI coding agents that each work in their own worktree.

```sh
cd ~/code/shop
barn link            # https://shop.localhost, its database, its .env
git worktree add ../shop-checkout -b checkout
                     # https://shop-checkout.shop.localhost, with its own copy of the database
```

> **Status:** pre-1.0. It works day to day, but commands, config and the Plugin API can still change between releases.

## What it does

- **HTTPS domains.** The main checkout is served at `https://<project>.localhost`, every other worktree at `https://<worktree>.<project>.localhost`, with a local CA Barn installs into your system's (and on WSL2, Windows') trust store. Extra HTTP Processes, such as Vite, get `https://<process>.<domain>`. Every name is under the Root Domain, `localhost` by default; set one you own to [open your Worktrees on your phone](docs/guides/other-devices.md) at the same URLs.
- **Native Processes that start lazily.** Your web server, queue worker and asset bundler run as ordinary processes on your machine, started on the first request and stopped when the worktree goes idle. Runtimes (PHP, Node, Ruby…) come from [mise](https://mise.jdx.dev).
- **Shared Services, also lazy.** Postgres, MySQL, MariaDB, Redis, Mailpit and RustFS (S3-compatible object storage) run as one container per engine and version, shared by every Project, started on first use. Mailpit's inbox and RustFS's S3 API and console are served over HTTPS at Service Domains such as `https://s3.barn.localhost`. Needs Podman (preferred) or Docker; SQLite Projects need neither.
- **A database per worktree.** Each worktree gets its own database (a copy of the main one, or a fresh one), plus a separate Test Database when your tests use one, so test runs never touch each other's data.
- **A Bucket per worktree.** A Project that declares RustFS gives each worktree its own private Bucket, a copy of the main one's, plus any public or private Buckets the Project declares, so no worktree sees or deletes another's files. Databases and Buckets of removed worktrees are kept for 24 hours before they're dropped.
- **An Env Patch, not an env rewrite.** Barn writes only the `.env` keys it owns (such as `APP_URL`, `DB_*`, `MAIL_*` and, with RustFS, `AWS_*`) and never touches the rest.
- **Config for your AI tools.** `barn harness add claude` (or `t3`) merges Barn's instructions into your agent's config files without overwriting yours.
- **A Dashboard** at `https://barn.localhost` (`barn.<Root Domain>`) to open any Worktree, see what failed and why, read logs and review changes.

## Plugins

Barn's knowledge of stacks, tools and services comes from **Plugins**: Laravel, Rails and Vite, the Postgres, MySQL, MariaDB, Redis, Mailpit and RustFS engines, and the Claude Code, T3 Code and Laravel Boost generators. They live in [getbarn/plugins](https://github.com/getbarn/plugins) and are listed in a signed Catalog. Barn fetches the ones a Project needs the first time you Link it, and again whenever it starts if any are missing, such as after an upgrade. You can also add your own (`barn plugin add <dir|github.com/owner/repo>`) or write one: see the [Plugin authoring guide](https://github.com/getbarn/plugins/blob/main/docs/authoring.md).

## Install

Barn runs on Linux (x86_64 and arm64) and WSL2 with systemd. You need git, the libcap tools (`getcap` and `setcap`), and for Services Podman or Docker; mise provides your Projects' runtimes.

```sh
curl -fsSL https://raw.githubusercontent.com/getbarn/barn/main/install.sh | sh
```

It downloads the latest release into `~/.local/bin/barn` after checking it against the release's checksums. Set `BARN_VERSION=v0.1.0` for a specific release, or `BARN_INSTALL_DIR` for another directory. Running it again upgrades Barn and restarts its service. Or, with Go 1.27:

```sh
go install github.com/getbarn/barn/cmd/barn@latest
```

Then set up the service, ports 80 and 443, and the local CA (it asks for sudo at most twice), and check everything:

```sh
barn install
barn doctor
```

### Port permissions and upgrades

On Linux and WSL2, `barn install` uses `sudo setcap` to grant the `barn` executable permission to bind privileged ports, including 80 and 443. It checks the result with `getcap` and leaves the host's port threshold alone. If this fails, install `libcap2-bin` on Debian or Ubuntu, or `libcap` on Fedora or Arch. Keep the binary on a Linux filesystem that supports file capabilities and honours them at execution time. On WSL2, use your Linux home directory. Retry `barn install`.

**Recommended upgrade** — run the download command above again. If the installed binary has the grant, the script asks sudo to restore it on the replacement before switching files. If granting or verifying it fails, the current binary and service stay in place. If you have custom file capabilities, the installer stops so you can review them before upgrading manually. Run `barn doctor` afterwards. If you replace the binary yourself, run `barn install` again, then `systemctl --user restart barn` and `barn doctor`.

**Existing installations** — older releases (under the previous name Laneway) may have lowered the port threshold for all users in `/etc/sysctl.d/99-laneway.conf`. Barn still recognises that setting. If you are migrating from an earlier Laneway install, disable the old service first (`systemctl --user disable --now laneway.service`) so it frees ports 80 and 443; Barn keeps its own state under `~/.local/state/barn` and `barn-*` containers. To migrate port permissions, check `getcap "$(command -v barn)"` for custom grants before proceeding. If it prints nothing, grant the installed binary permission with `sudo setcap cap_net_bind_service=ep "$(command -v barn)"` and verify `getcap "$(command -v barn)"` shows `cap_net_bind_service=ep`. Check that no other application relies on the lower threshold. If `/etc/sysctl.d/99-laneway.conf` contains only the original setting, remove that file, reboot to restore the host's configured policy, then run `barn doctor`.

## Quick start

```sh
cd ~/code/my-laravel-app     # any git repository
barn link                    # shows the .env changes it will make, then Links the Project
barn worktree ready          # waits for its database and setup steps
barn open                    # https://my-laravel-app.localhost
```

`barn info` shows the worktree's URL, Processes, databases, Buckets and Services; `barn status` lists every Project and its Worktrees, with whether each Worktree's work is merged into the Default Branch. `barn init` writes the resolved config to `barn.toml`, so you can see and change what Barn runs. `barn help` lists every command.

For a full walkthrough, from a fresh machine to a Laravel + React + Postgres app with worktrees, see [docs/guides/laravel-react-postgres.md](docs/guides/laravel-react-postgres.md). It ends with object storage: a Bucket per worktree for Laravel's `s3` disk. For MariaDB, including an app on Laravel's `mysql` connection whose production runs MariaDB, see [docs/guides/mariadb.md](docs/guides/mariadb.md). To open your Worktrees on your phone or another of your devices, see [docs/guides/other-devices.md](docs/guides/other-devices.md).

## Learn more

- [GLOSSARY.md](GLOSSARY.md): the words Barn uses (Project, Worktree, Process, Service, Plugin…) and what they mean.
- [docs/adr](docs/adr): the decisions behind its design.

## Development

```sh
go test ./...                                              # fast suite: a real daemon, fake container engine
BARN_SLOW=1 go test ./e2e -run RealContainerEngine      # slow tier: real Docker and Podman
```

Issues and pull requests: [github.com/getbarn/barn](https://github.com/getbarn/barn). See [CONTRIBUTING.md](CONTRIBUTING.md), and [docs/development-flow.md](docs/development-flow.md) for how features, fixes and releases flow through this repository and getbarn/plugins.

## License

Barn is licensed under the [Apache License 2.0](LICENSE).
