# Threat model

This file lists what Steampipe protects, who can reach it from outside, and the control that holds each trust boundary. A change that touches a boundary is checked against the control named here, and a change that adds, removes or weakens a control updates this file in the same PR.

`threat_model_test.go` keeps the file honest. Each boundary below ends with **Anchors**: a file and a line of text that must stay in it. If a change removes or weakens the code an anchor points at, the test fails until the change and this file are reviewed together. An anchor is a tripwire, not a proof that the control works.

## What runs where

Steampipe is a command line tool. It starts an embedded PostgreSQL with a foreign data wrapper (FDW) on the user's own machine, and one plugin process per plugin. The plugin processes call cloud and SaaS APIs with the credentials in the user's config files. Steampipe has no hosted service: the attacker is anyone or anything that can reach the user's machine, the user's registry traffic, the user's config directory or this repo's CI.

## Assets

| Asset | Where it lives | Why it matters |
|---|---|---|
| Local database and its passwords | `~/.steampipe/db/`, and a password file in the install directory (mode 0600) | A query against its foreign tables runs with the user's cloud credentials, so whoever can connect can read what those credentials can. It also holds any tables the user creates. Steampipe does not store fetched rows in it: the query cache sits in the memory of each plugin process. The `steampipe` role can read every connection's tables and can create, change and drop its own tables in the `public` schema. The `root` role has full control. |
| Pipes tokens | A token file written by `steampipe login`, or `PIPES_TOKEN`, or `pipes_token` in a workspace profile | Acts as the user on Turbot Pipes: reads workspaces and uploads snapshots. |
| Connection credentials in config files | `~/.steampipe/config/*.spc`, and the cloud provider's own files and environment that plugins read | Hold access keys, tokens and passwords for the user's cloud accounts. |
| The installed binaries | The database and FDW from `ghcr.io/turbot/steampipe`, and plugin binaries in `~/.steampipe/plugins/` | They run as the user, with the user's credentials in their environment. |
| CI release secrets | `RELEASE_APP_PRIVATE_KEY`, `RELEASE_SIGNING_KEY`, `RELEASE_SIGNING_PASSPHRASE`, `SHIPYARD_SLACK_BOT_TOKEN`, and the cloud test secrets `SPIPETOOLS_TOKEN` and `SPIPETOOLS_PG_CONN_STRING` | They sign and publish the release every user installs, and open the cloud test workspace. |

## Who can reach it from outside

- **Other OS users on the same machine**: can reach the database over TCP on localhost, and read any file the install directory's modes allow.
- **Other machines**: can reach the database when it listens on a network address. `steampipe service start` listens on all interfaces by default (`--database-listen network`, which is `*`); a database started implicitly by `steampipe query` or `steampipe plugin` listens on `localhost` only. A remote client must pass `scram-sha-256` as the `steampipe` role.
- **A registry, or whoever sits between it and the user**: supplies the database image, the FDW image and every plugin image.
- **Whoever writes a config file or a workspace profile**: Steampipe takes its connections, options and token from there.
- **A plugin author**: a plugin is code that runs as the user.
- **A contributor's pull request**: runs in CI. A pull request into `develop` must never see a release or cloud secret.

## Boundaries and their controls

### 1. Database and FDW image downloads

The database and FDW arrive as OCI images from `ghcr.io/turbot/steampipe`. The registry host and path are constants in the binary, so a config file cannot point a database install somewhere else. The pull goes over TLS through the OCI client in pipe-fittings, which checks each blob it reads against the digest in the manifest. The database install is atomic: files go to a staging directory first and are swapped in whole, so a download that fails part way leaves the old install in place. The FDW files are moved in one by one. The digest of what was installed is recorded in the version file.

Both images are pinned: the download asks for the manifest digest in `pkg/constants/db.go` (`PostgresImageDigest`, `FdwImageDigest`), not for the tag, so an image pushed later under the same tag is not installed. The installer then checks that the image's own version is the one the release expects, so a version bumped without its digest fails the install. The images carry no signature that Steampipe checks: a pin is only as good as the digest committed to the source, so a change to one is reviewed as a change to what every user installs. `PostgresImageDigest` also decides when the database is reinstalled.

Anchors:

- `pkg/constants/db.go` contains `ghcr.io/turbot/steampipe/db:14.24.0`
- `pkg/constants/db.go` contains `"ghcr.io/turbot/steampipe/fdw:" + FdwVersion`
- `pkg/ociinstaller/pinned_image_ref.go` contains `pinnedImageRef(constants.PostgresImageRef, constants.PostgresImageDigest)`
- `pkg/ociinstaller/pinned_image_ref.go` contains `pinnedImageRef(constants.FdwImageRef, constants.FdwImageDigest)`
- `pkg/ociinstaller/pinned_image_ref.go` contains `NewImageRef(ref + "@" + digest)`
- `pkg/ociinstaller/db.go` contains `imageRef := dbImageRef()`
- `pkg/ociinstaller/db.go` contains `imageDownloader.Download(ctx, imageRef, ImageTypeDatabase`
- `pkg/ociinstaller/db.go` contains `checkPinnedVersion(imageRef, image.Config.Database.Version, constants.DatabaseVersion)`
- `pkg/ociinstaller/db.go` contains `stagingDest := dest + ".staging"`
- `pkg/ociinstaller/db.go` contains `v.EmbeddedDB.ImageDigest = string(image.OCIDescriptor.Digest)`
- `pkg/ociinstaller/fdw.go` contains `imageRef := fdwImageRef()`
- `pkg/ociinstaller/fdw.go` contains `imageDownloader.Download(ctx, imageRef, ImageTypeFdw`
- `pkg/ociinstaller/fdw.go` contains `checkPinnedVersion(imageRef, image.Config.Fdw.Version, constants.FdwVersion)`
- `pkg/ociinstaller/fdw.go` contains `v.FdwExtension.ImageDigest = string(image.OCIDescriptor.Digest)`

### 2. Plugin images from any registry

A user can install a plugin from any registry by naming its full image ref, and a plugin is code that runs as the user. The control is the user's choice of ref, plus an optional pin: a ref of the form `name@sha256:<64 hex>` installs only that digest, and the install fails if the registry returns another. A bare name resolves under the Turbot registry. For a registry other than Turbot's, credentials come from the user's Docker config, never from Steampipe's own store.

Anchors:

- `pkg/plugin/actions.go` contains `IsDigest()`
- `pkg/plugin/actions.go` contains `ociinstaller.InstallPlugin(ctx, InstallRef(plugin)`
- `cmd/plugin.go` contains `constants.BaseImageRef`

### 3. The local database socket and network listener

Postgres listens on `localhost` when Steampipe starts it for a query, and on all interfaces when the user runs `steampipe service start` without `--database-listen local`. Its unix socket sits in the data directory (or the directory in `STEAMPIPE_DATABASE_SOCKET_DIR`, which Steampipe refuses if another user could write to it), with mode 0700, so only the user who runs Steampipe can open it. `pg_hba.conf` gives the `root` role access over that socket only. The `steampipe` role reaches the server over TCP from the same host without a password (`samehost trust`), and from any other address only with `scram-sha-256`. `CONNECT` is revoked from `PUBLIC` on `postgres` and `template1`, so the `steampipe` role reaches only its own database. Steampipe writes `pg_hba.conf` with a checksum, refuses to start the database if someone edited the file it wrote, and leaves a user's own file as it is. The generated passwords are written with mode 0600.

TLS: the server generates a self-signed root and server certificate (the keys are written with mode 0600) and turns `ssl` on when both exist. If generation fails, Steampipe warns and serves without SSL. The `ssl_passphrase_command` reads the passphrase from the postgres environment, never from its command line, which any local user can read.

Known gap: a `service start` database is reachable from the network by default, and the only control on a remote client is the `steampipe` role's password. A user who does not want that starts it with `--database-listen local`, or sets `listen` in the `options "database"` block of a config file.

Known gap: `samehost trust` means any local OS user can connect to the database over TCP as `steampipe`. Controls on the role's privileges, not on the connection, are what limit what such a user can do.

Anchors:

- `cmd/service.go` contains `string(db_local.ListenTypeNetwork)`
- `pkg/db/db_local/local_db_client.go` contains `StartListenType(ListenTypeLocal).ToListenAddresses()`
- `pkg/constants/pg_hba.go` contains `host  all steampipe samehost trust`
- `pkg/constants/pg_hba.go` contains `local all root      trust`
- `pkg/constants/pg_hba.go` contains `host  all steampipe all      scram-sha-256`
- `pkg/db/db_local/root_socket.go` contains `unix_socket_permissions=0700`
- `pkg/db/db_local/pg_hba.go` contains `pgHbaEdited`
- `pkg/db/db_local/password.go` contains `0600`
- `pkg/db/db_local/start_services.go` contains `"-c", fmt.Sprintf("ssl=%s", sslStatus())`
- `pkg/db/db_local/start_services.go` contains `ssl_passphrase_command`
- `pkg/db/sslio/sslio.go` contains `0600`

### 4. Pipes login and token storage

`steampipe login` runs a web login, exchanges the code for a token, and saves it through pipe-fittings, which writes the token file with mode 0600. The token reaches a run from one of five places, later ones winning: the saved file, the default workspace profile, the `PIPES_TOKEN` environment variable, an explicitly chosen workspace profile, and the `--pipes-token` flag, which shows on the command line and in the process list.

Anchors:

- `cmd/login.go` contains `pipes.SaveToken(token)`
- `pkg/cmdconfig/cmd_hooks.go` contains `pipes.LoadToken()`
- `pkg/cmdconfig/cmd_hooks.go` contains `constants.EnvPipesToken`

### 5. Config file loading

Steampipe reads `.spc` files from its config directory and the workspace profile directory. They can carry connection credentials, so Steampipe creates its own default files, `default.spc` and `default.spc.sample`, with mode 0600. The sample workspace profile that pipe-fittings writes next to them has mode 0755 and holds no credentials. A file that fails to parse is dropped with a warning naming it, and the other files still load. The connection config and the workspace profile folder are loaded by separate paths, and both drop a bad file.

Known gap: `steampipe plugin install` copies the plugin's sample `.spc` file into the config directory with the mode the file has in the plugin image, less the user's umask, and not 0600. Users add credentials to that file, so if the image ships it readable by all, another OS user on the machine can read them. A user can close this with `chmod 600` on the file. An install never overwrites a config file that is already there.

Anchors:

- `pkg/steampipeconfig/load_config.go` contains `DefaultConnectionConfigContent), 0600)`
- `pkg/steampipeconfig/load_config.go` contains `func DropFilesWithErrors`
- `pkg/steampipeconfig/valid_config_dir.go` contains `func ValidConfigDir`

### 6. The plugin manager's gRPC to plugin processes

The plugin manager starts each plugin as a child process and talks to it over gRPC on a local socket that go-plugin creates for each process. The client allows the gRPC protocol only and checks go-plugin's handshake cookie, so a process that does not speak the plugin protocol is refused. The cookie is a fixed string, not a secret: it keeps a stray executable from being taken for a plugin, and does not authenticate a local attacker. Each plugin is a separate OS process with its own memory limit.

Anchors:

- `pkg/pluginmanager_service/plugin_manager.go` contains `AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC}`
- `pkg/pluginmanager_service/plugin_manager.go` contains `sdkshared.Handshake`
- `pkg/pluginmanager_service/plugin_manager.go` contains `pluginshared.Handshake`
- `pkg/pluginmanager_service/grpc/shared/interface.go` contains `PLUGIN_MANAGER_MAGIC_COOKIE`

### 7. CI workflows that hold release secrets

- **A pull request into `develop` gets no release or cloud secret.** `test-pr.yml` and the test workflows it calls have `contents: read` and use no secret. The cloud acceptance blocks skip themselves on a pull request. `shipyard-pr.yml` runs on `pull_request_target` with a token scoped by its `permissions` and passes no secret.
- **`shipyard-release.yml` does run on pull requests into `main` and `main-*`**, the release PR, and passes the four release secrets to the router there. What holds is that only people with write access can open a branch in this repo, GitHub withholds secrets from a `pull_request` run from a fork, and the router is pinned to `@v0` in a file nobody edits by hand.
- **Cloud test secrets reach only merged code.** `13-test-acceptance-cloud.yaml` runs on pushes to `develop` in the `cloud-tests` environment, which only `develop` and `main` can use.
- **Release secrets reach only the shared release router.** `shipyard-release.yml` starts with `permissions: {}`, grants a permission per job, passes the four release secrets by name to `turbot/shipyard-workflows` at `@v0`, and does not run for a push or dispatch by a bot, except three named bot accounts. The file is identical in every repo and is never edited by hand.
- **Changes under `.github/` need a release approver.** `CODEOWNERS` names `@turbot/pipelings-release-approvers` for the folder.
- The acceptance workflow pins `actions/checkout` by commit sha.

Anchors:

- `.github/CODEOWNERS` contains `@turbot/pipelings-release-approvers`
- `.github/workflows/13-test-acceptance-cloud.yaml` contains `environment: cloud-tests`
- `.github/workflows/shipyard-release.yml` contains `permissions: {}`
- `.github/workflows/shipyard-release.yml` contains `uses: turbot/shipyard-workflows/.github/workflows/router.yml@v0`
- `.github/workflows/test-pr.yml` contains `contents: read`
- `.github/workflows/11-test-acceptance.yaml` contains `uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1`

## Keeping this file current

- A PR that changes a boundary above changes its paragraph and anchors in the same PR.
- A new boundary gets a numbered section with at least one anchor. The test fails on a section with none.
- Security audits read this file first and check the code against each control. A control the code no longer matches is a finding, whichever side is stale.
