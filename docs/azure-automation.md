# Azure Automation

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). An automation account keeps Python runbooks, runs them as jobs, and starts them by schedules. Everything is kept across a restart with `--state`.

A runbook runs in the simulator's own CPython 3.12, in a sandbox. It sees no file, environment variable, process or network of your computer. It gets no credentials and no identity. Only the configured Azure owner (`--cloud-storage-owner`) can use the accounts, with the local access token.

## Connect

Azure Automation is a part of [Azure Resource Manager](azure-catalog.md): `Microsoft.Automation`, api-version `2024-10-23`. A client of `azure-mgmt-automation` takes the address `http://127.0.0.1:<port>/_simulator/providers/azure-arm` and sends the header `X-Simulator-Token`.

```python
account = ("my-group", "my-account")
automation.automation_account.create_or_update(*account, {"name": "my-account", "location": "eastus", "properties": {"sku": {"name": "Basic"}}})
automation.runbook.create_or_update(*account, "Hello", {"location": "eastus", "properties": {"runbookType": "Python3", "draft": {}}})
automation.runbook_draft.begin_replace_content(*account, "Hello", "import sys\nprint('Hello,', sys.argv[1])\n").result()
automation.runbook.begin_publish(*account, "Hello").result()
automation.job.create(*account, "job-1", {"properties": {"runbook": {"name": "Hello"}, "parameters": {"[PARAMETER 1]": "Ada"}}})
automation.job.get(*account, "job-1").status  # New, Running, then Completed or Failed
automation.job.get_output(*account, "job-1")
```

## What works

| Area | What there is |
| --- | --- |
| Accounts | Create, read, update, list, delete. Deleting an account deletes all that is in it |
| Runbooks | Type `Python3`. The states `New`, `Published` and `Edit`, a draft, publishing, and going back to the published text |
| Jobs | Create, read, list, stop, output, streams, and the text that ran |
| Schedules | `OneTime`, `Minute` from 15 minutes, `Hour`, `Day`, `Week` with days, `Month` with days or with days of the week, an end, a time zone, on and off |
| Job schedules | Link a schedule to a published runbook, with parameters |

- **A job runs the published text** that the runbook had when the job was created.
- **Parameters** reach the script in `sys.argv` from index 1. They come in the order of their names, the shorter name first, so `[PARAMETER 1]`, `[PARAMETER 2]` and so on keep their order.
- **Streams**: a line that begins with `ERROR:`, `WARNING:`, `DEBUG:` or `VERBOSE:` goes to that stream, and every other line to `Output`. Verbose lines are kept only when `logVerbose` is on. What Python writes to `stderr` follows after the rest and counts as output. Lines of one stream that follow each other are one record. The streams appear when the job has ended, with the time of its end.
- **A job fails** when the script raises an error or ends with a status other than 0. `exception` has the last line.
- **Stopping the simulator** ends the job that runs. It is `Failed` after the restart and does not run again. Jobs that wait run after the restart.
- **A schedule** whose times passed while the simulator was off starts one job. Days, weeks and months keep the time of the clock in the time zone. A month without the day is left out.

## Limits

| Item | Limit |
| --- | --- |
| Accounts | 10 |
| Runbooks, schedules and job schedules | 100 of each in an account |
| Text of a runbook | 64 KiB. 16 MiB for all, drafts included |
| Run | 30 seconds. One job at a time; it takes turns with other background work of the simulator |
| Jobs that wait or run | 20 in an account. `429` for more |
| Jobs kept | The last 100 of an account, and 16 MiB for all |
| Output | 64 KiB and 200 records of a job |
| Parameters | 50 and 32 KiB for a job |

## What is different or refused

- Other runbook types are refused: PowerShell, graphical runbooks and Python 2. Azure offers Python 3.10 or 3.8, and the simulator runs 3.12.
- There are no packages besides the standard library, and no module `automationassets`.
- A start time only has to be in the future.
- Time zones need an IANA name, such as `Asia/Tokyo`. The names of Windows are refused.
- `publishContentLink`, `draftContentLink`, `runtimeEnvironment`, `runOn`, customer-managed keys and `publicNetworkAccess` `false` are refused.
- `501`: variables, credentials, certificates, connections, webhooks, access keys, modules and packages, Hybrid Runbook Workers, source control, test jobs, suspend and resume, and `$filter` is refused with `400`.
- The texts and outputs are stored without encryption, so use dummy values only.

## Test

`test/e2e/azure_automation.py` runs jobs and a schedule on the built simulator, with refusals, a restart and a second team. `test/e2e/azure_catalog_fixtures/Microsoft.Automation.json` calls every operation with the official client.
