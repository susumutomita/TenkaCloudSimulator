# Azure Functions

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). A function app runs Python code that you deploy as a ZIP file. HTTP requests, timers and messages of Queue Storage start the functions. Everything is kept across a restart with `--state`.

The code runs in the simulator's own CPython 3.12, in a sandbox. It sees no file, environment variable, process or network of your computer. **There are no function keys and no publishing credentials.** Only the configured Azure owner (`--cloud-storage-owner`) can deploy and call, with the local access token.

## Connect

1. Create the app through [Azure Resource Manager](azure-catalog.md) as `Microsoft.Web/sites` (api-version `2025-05-01`), with `kind` `functionapp,linux` and `properties.siteConfig.linuxFxVersion` `Python|3.12`. A plan in `serverFarmId` is optional and must be for Linux.
2. Deploy a ZIP file.
3. Call the functions. An address is that of Azure without `https://`, below `http://127.0.0.1:<port>/_simulator/providers/azure-functions/`.

Send the header `X-Simulator-Token` in every request.

```sh
base=http://127.0.0.1:4566/_simulator/providers/azure-functions
curl -H "X-Simulator-Token: $token" --data-binary @app.zip "$base/<app>.scm.azurewebsites.net/api/zipdeploy"
curl -H "X-Simulator-Token: $token" "$base/<app>.azurewebsites.net/api/hello?name=Ada"
```

This is a `function_app.py` for the ZIP file. It needs a `host.json` with `{"version": "2.0"}` beside it, at the root of the ZIP file:

```python
import logging

import azure.functions as func

app = func.FunctionApp(http_auth_level=func.AuthLevel.ANONYMOUS)


@app.route(route="hello")
def hello(req: func.HttpRequest) -> func.HttpResponse:
    logging.info("hello was called")
    return func.HttpResponse(f"Hello, {req.params.get('name', 'you')}.")


@app.timer_trigger(arg_name="timer", schedule="0 */5 * * * *")
@app.queue_output(arg_name="out", queue_name="work", connection="AzureWebJobsStorage")
def tick(timer: func.TimerRequest, out: func.Out[str]) -> None:
    out.set("a message")


@app.queue_trigger(arg_name="message", queue_name="work", connection="AzureWebJobsStorage")
def work(message: func.QueueMessage) -> None:
    logging.info("got %s", message.get_body().decode())
```

An HTTP function must say `anonymous`, because every other level needs a key. The access token of the simulator still protects it. When the level is left out, Azure means `function`, so the simulator refuses the package and says so.

## What works

| Area | What there is |
| --- | --- |
| Resource Manager | `WebApps_{CreateOrUpdate,Get,Update,Delete,List,ListByResourceGroup}`, `Start`, `Stop`, `Restart`, `GetConfiguration`, `UpdateApplicationSettings`, `ListApplicationSettings`, `ListFunctions`, `GetFunction`, `SyncFunctionTriggers`, `ListDeployments`, `GetDeployment` |
| Deployment | `POST /api/zipdeploy` with `isAsync`, `GET /api/deployments`, `/api/deployments/{id}` and `/api/deployments/latest` on `<app>.scm.azurewebsites.net` |
| Programming models | `function_app.py` with decorators and blueprints, or a `function.json` in a folder for each function. Functions can be `async` |
| HTTP | Routes with variables, constraints, optional and catch-all variables, `routePrefix`, methods, `HttpRequest`, `HttpResponse`, a returned `str`, `204` for no value |
| Timer | NCRONTAB expressions with five or six fields in UTC, `runOnStartup`, `useMonitor`, `past_due`, `%SETTING%` |
| Queue Storage | Trigger and output, base64 or plain texts, `visibilityTimeout`, `maxDequeueCount` and the queue `<name>-poison` |
| App settings | Environment variables of the code, `AzureWebJobs.<function>.Disabled`, `%SETTING%` in schedules and queue names |
| Logs | `GET /api/vfs/LogFiles/Application/Functions/Function/<function>/` on the `scm` host lists a file for each run |

- **A package is loaded once at the deployment.** If it has a fault, the deployment fails with `400` and a reason, and the app keeps its old code. Azure accepts such a package and shows the fault later.
- **After a change of the app settings**, the functions are loaded again before the next call. When that fails, calls get `503` with the reason, and `ListFunctions` gets `400`.
- **A function that raises an error** gives `500` without a body. The log has the traceback. The response header `X-Simulator-Invocation-Id` names the run in the log.
- **Queues** are those of the simulator's one storage account. Leave `AzureWebJobsStorage` out, or set `AzureWebJobsStorage__accountName`. Another connection name needs `<name>__accountName`. A connection string with a key is refused.
- **A message** is hidden for ten minutes while its function runs. It is deleted after a success, and visible again after a failure.
- **A timer** that was missed by more than a minute, because the app or the simulator was stopped, runs once with `past_due`. With `useMonitor` `false` it does not.

## Limits

| Item | Limit |
| --- | --- |
| Function apps | 20 |
| ZIP file | 256 KiB, 1 MiB unpacked, 62 Python files |
| Functions in an app | 64 |
| Run | 10 seconds, or a shorter `functionTimeout` |
| HTTP request | 64 KiB, 32 KiB of headers, 8 KiB of path and query |
| Runs at the same time | 2 with the other services of the simulator; 1 for timers and queues. `429` when more than 10 wait |
| App settings | 48 and 6 KiB in an app |
| Code of all apps | 16 MiB |
| Logs | The last 100 runs of an app, 32 KiB of each, 16 MiB of all apps |
| Deployments shown | The last 10 of an app |
| Queue messages that one run sends | 100 |

## What is different or refused

- The module `azure.functions` is the simulator's own. It has `FunctionApp`, `Blueprint`, `HttpRequest`, `HttpResponse`, `HttpMethod`, `AuthLevel`, `TimerRequest`, `QueueMessage`, `Out` and `Context`. A package that brings a module `azure` is refused.
- Nothing is installed or built. `requirements.txt` may name `azure-functions` only, or packages in pure Python that the ZIP file holds in `.python_packages/lib/site-packages`. Compiled packages do not work.
- Each run starts a new interpreter. A global variable does not last until the next run, and a run costs about a second.
- Refused by name: other triggers and bindings, unknown members of `host.json` and `function.json`, regular expressions in routes, `local.settings.json`, and files other than Python, `host.json`, `function.json` and `requirements.txt`.
- `batchSize`, `newBatchThreshold`, `maxPollingInterval`, `logging` and `extensionBundle` of `host.json` are read and change nothing: one function runs at a time and gets one message.
- `501`: the addresses `/admin` and `/runtime`, which need a master key, and the other addresses of the `scm` host.
- Function and host keys, publishing profiles, slots, custom domains, web apps, containers, other languages, Durable Functions and Flex Consumption settings do not exist.
- App settings that refer to Key Vault are refused. App settings are stored without encryption, so use dummy values only.
- A function may set the response headers `Content-Type`, `Content-Language`, `Content-Disposition`, `ETag`, `Last-Modified`, `Vary` and `Retry-After`. Others are dropped, and a browser shows a returned page without scripts.
- A run over the time limit gives `504`. Azure closes such a connection after 230 seconds.

## Test

`test/e2e/azure_functions.py` deploys and calls an app on the built simulator, with timers, queues, refusals, a restart and a second team.
