package functions

import "github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"

// APIVersion is the runtime of Azure Functions whose behaviour is followed.
const APIVersion = "4.x"

// operations are the addresses of the two hosts of an app, for the reference.
// Their names are those of the simulator: there is no official specification.
var operations = []dataplane.Operation{
	{ID: "InvokeHttpFunction", Method: "GET", Path: "/{app}.azurewebsites.net/api/{route}"},
	{ID: "InvokeHttpFunctionWithBody", Method: "POST", Path: "/{app}.azurewebsites.net/api/{route}", Body: map[string]any{"name": "test"}},
	{ID: "ZipDeploy", Method: "POST", Path: "/{app}.scm.azurewebsites.net/api/zipdeploy", Query: []string{"isAsync"}, Media: "application/zip", Body: "The ZIP file"},
	{ID: "ListDeployments", Method: "GET", Path: "/{app}.scm.azurewebsites.net/api/deployments"},
	{ID: "GetDeployment", Method: "GET", Path: "/{app}.scm.azurewebsites.net/api/deployments/{id}"},
	{ID: "ListFunctionLogs", Method: "GET", Path: "/{app}.scm.azurewebsites.net/api/vfs/LogFiles/Application/Functions/Function/{function}/"},
	{ID: "GetFunctionLog", Method: "GET", Path: "/{app}.scm.azurewebsites.net/api/vfs/LogFiles/Application/Functions/Function/{function}/{file}"},
}

// Reference is the OpenAPI document of the two hosts of an app below base.
func Reference(base string) map[string]any {
	return dataplane.Reference("Azure Functions", APIVersion, base,
		"Replace {app} with the name of a function app that was created through Azure Resource Manager. An address is that of Azure without https://. No keys exist.", operations)
}

// Operations are the names of the served addresses.
func Operations() []string {
	names := []string{}
	for _, o := range operations {
		names = append(names, o.ID)
	}
	return names
}

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"Functions run in the simulator's own CPython 3.12, in a sandbox without files, environment variables, processes or network of the host. The runtime is Python|3.12 on Linux only. Other languages, containers, web apps, slots, Durable Functions and the Flex Consumption settings do not exist.",
	"Only the configured local owner may deploy and call. There are no function keys, host keys, publishing credentials or admin addresses, so an HTTP function must have the authLevel anonymous. A function that asks for a key is refused at the deployment.",
	"HTTP, timer and Queue Storage triggers, with the http and queue outputs. Other triggers and bindings are refused by name. The simulator provides the module azure.functions with what these need; the official package cannot replace it.",
	"Timers have NCRONTAB expressions in UTC. A run that was missed by more than a minute happens once, with past_due. Queues are those of the one storage account of the simulator, without a connection string. One function runs at a time and gets one message; batchSize, newBatchThreshold and maxPollingInterval are accepted without an effect. A message moves to <queue>-poison after maxDequeueCount failures, and a run sends at most 100 messages.",
	"A package has at most 256 KiB, 1 MiB unpacked, 62 Python files and 64 functions. It is loaded once at the deployment, and a package with a fault changes nothing. Packages are never built or installed: put pure Python into .python_packages/lib/site-packages.",
	"A run ends after 10 seconds or the shorter functionTimeout. A request has at most 64 KiB, and 32 KiB of headers. Two runs at a time share the interpreter with the other services of the simulator; more than 10 waiting ones get 429. Every run starts anew: global variables do not last.",
	"20 function apps, 48 app settings with 6 KiB in an app, and 16 MiB of code in all apps. App settings are stored without encryption. Connection strings with keys and references to Key Vault are refused.",
	"The logs of the last 100 runs of an app and at most 16 MiB of all apps are kept, 32 KiB of each run. There is no Application Insights.",
}
