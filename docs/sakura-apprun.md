# Sakura AppRun (shared)

The optional Sakura provider serves the control API of AppRun共用型 as saved configuration. **No container runs, no image is pulled, and no public URL answers.** Start it as [Sakura Disk metadata](sakura.md#explicit-startup) says; `--enable-sakura-disks` enables this API too. Path: `/_simulator/providers/sakura/cloud/api/apprun/1.0/apprun/api/`.

The official sources are the [API definition](https://manual.sakura.ad.jp/api/cloud/apprun/) (1.5.0), the [manual](https://manual.sakura.ad.jp/cloud/apprun/about.html) and [sacloud-sdk-go](https://github.com/sacloud/sacloud-sdk-go) v0.11.0. Where they say nothing, this page writes "simulator's choice".

| Paths | Methods |
|---|---|
| `user` | GET, POST |
| `applications`, `applications/{id}` | GET, POST, PATCH, DELETE |
| `applications/{id}/status` | GET |
| `applications/{id}/versions`, `…/{version_id}` | GET, DELETE |
| `applications/{id}/versions/{version_id}/status` | GET |
| `applications/{id}/traffics` | GET, PUT |
| `applications/{id}/packet_filter` | GET, PATCH |

These are all operations of the definition. Only the configured owner is admitted. Before `POST user` every other operation answers 403.

## What the answers mean

* **Status.** Always `UnHealthy`, with the message that the simulator runs no container. Of the three official states it is the only one that is true here: `Healthy` would claim a running container, and `Deploying` one that will come.
* **Public URL.** `public_url` is a required field and is always empty, because nothing would answer. The service, too, opens it only for a healthy application.
* **Versions.** Creating an application and every change of its configuration makes a version; the same configuration makes none. An application keeps 5. The next one removes the oldest version that no traffic is pinned to. The latest version and a version with pinned traffic cannot be deleted.
* **Traffic.** 1 to 4 targets that add up to 100, each `is_latest_version: true` or a `version_name`. The share of the latest version moves to each new one; `all_traffic_available: true` gives it everything. The shares are saved and route nothing.
* **Packet filter.** Up to 10 IPv4 sources, saved without effect; enabling it needs at least one.
* **Secrets.** A value in `secret` and a registry `password` are checked and then forgotten: nothing here would use them, and the API never answers them. The names are kept, so a PATCH can leave a value out, or send `action: keep`, if the latest version has it. A PATCH that carries a value always makes a new version, since there is nothing to compare it with. A value in `env` is kept and answered as it is.

## Checks and limits

5 applications with unique names; exactly 1 component; the official ranges of timeout, scale and concurrency; the five offered pairs of vCPU and memory; the reserved ports 8008, 8012, 8013, 8022, 8443, 9090 and 9091; 100 variables of at most 128 bytes (name) and 512 bytes (value) without the reserved names; 5 probe headers. Server, username and password of a registry are given together (simulator's choice). A field that is unknown, repeated or written in another case is refused, and a body has at most 64 KiB.

Lists take `page_num`, `page_size` (1 to 100, default 50), `sort_order` and `sort_field`. The definition does not list the fields; the simulator takes `created_at` and `name`, which the manual names.

## Local console

With the provider enabled, select **Sakura Cloud → AppRun** or open `/_simulator/console/#/sakura-apprun`. The configured owner uses the same database as the control API. AppRun requests do not specify a zone. The [host configuration](sakura.md#explicit-startup) still binds the database to one environment, project, zone and owner. The screen follows the [shared AppRun quickstart](https://manual.sakura.ad.jp/cloud/apprun/getting_started.html) and [API 1.5.0](https://manual.sakura.ad.jp/api/cloud/portal/openapis/apprun-shared-api.json). We have not compared it with a signed-in Sakura account.

1. Choose **Enable AppRun** to register the local user if needed. Simply opening the page makes no changes.
2. Choose **Create application**. Enter the name, a component name and a public image name, for example `registry.invalid/web:1`. Choose a vCPU and memory pair and set the port, timeout, minimum and maximum instance counts and target concurrency. No image is fetched.
3. Open an application to see its saved settings, versions and traffic shares. **Edit settings** sends only the numeric fields you changed. Other fields, including settings added through the API, stay as they are. Concurrent writes to the same field take effect in the order the server applies them.
4. Choose **Delete application** and enter the exact name to delete the configuration, including all its versions. For a name containing control characters use the API.

An unsuccessful read or write leaves the form closed. **Refresh** reads the server again without repeating the write. If a change was acknowledged and only the next read failed, the screen reports both outcomes. The version and traffic lists use separate reads. If the configuration changes between requests, refresh to see the latest state.

Component changes, environment variables, registry accounts, probes, version deletion, traffic changes and packet filters are available through the API only.

## Not implemented

Running containers, scaling, probes, logs, metrics, AppRun専有型 and Terraform checks.

## Verification

`go test ./internal/sakura/apprun` covers the decisions, `test/e2e/sakura_object_storage.py` one application of the built binary. The client tests in `tools/console/test/sakura-apprun.test.mjs` check projection and request shape. Run `python3 test/e2e/sakura_apprun_console.py` after building the simulator to check the console and native API together in Chromium. The finite model `formal/SakuraAppRunConsole.tla` checks operation selection, stale replies and recovery after a write for two view contexts with at most two further reads in each. It abstracts the browser and the API.
