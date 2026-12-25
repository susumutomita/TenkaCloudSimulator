package arm

import (
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/recurrence"
)

// automation holds the accounts, runbooks and schedules of Azure Automation.
// The package internal/azure/automation keeps the text of the runbooks, runs
// the jobs and serves the actions.
var automation = &Provider{
	Namespace: "Microsoft.Automation", APIVersion: "2024-10-23", Title: "Automation", Issues: catalogIssue,
	Types: []*ResourceType{{
		Name: "automationAccounts", Title: "Automation accounts", Limit: 10,
		NamePattern: name(`^[A-Za-z][A-Za-z0-9-]{4,48}[A-Za-z0-9]$`),
		Generate:    map[string]any{"properties.state": "Ok", "properties.creationTime": "$created", "properties.lastModifiedTime": "$now", "properties.sku.name": "Basic"},
		Unsupported: map[string]string{
			"properties.encryption.keyVaultProperties": "customer-managed keys are not simulated.",
			"properties.encryption.identity":           "customer-managed keys are not simulated.",
		},
		Check: func(c *Change) error {
			if strings.EqualFold(text(c.Document, "properties.encryption.keySource"), "Microsoft.Keyvault") {
				return refuse("Member 'properties.encryption.keySource' must be Microsoft.Automation: customer-managed keys are not simulated.")
			}
			if public, given := lookup(c.Document, "properties.publicNetworkAccess"); given && public != true {
				return refuse("Member 'properties.publicNetworkAccess' cannot be false: there are no private endpoints.")
			}
			return nil
		},
		Form: []string{"properties.sku.name"}, Defaults: map[string]any{"properties.sku.name": "Basic"},
	}, {
		Name: "automationAccounts/runbooks", Title: "Runbooks", Limit: 100,
		NamePattern: name(`^[A-Za-z][A-Za-z0-9_-]{0,62}$`),
		Generate: map[string]any{"properties.creationTime": "$created", "properties.lastModifiedTime": "$now",
			"properties.logVerbose": false, "properties.logProgress": false, "properties.logActivityTrace": int64(0)},
		Unsupported: map[string]string{
			"properties.publishContentLink":     "nothing is downloaded; send the text to draft/content and publish it.",
			"properties.draft.draftContentLink": "nothing is downloaded; send the text to draft/content.",
			"properties.runtimeEnvironment":     "runtime environments are not simulated.",
		},
		Check: checkRunbook,
		Form:  []string{"properties.runbookType", "properties.description"}, Defaults: map[string]any{"properties.runbookType": RunbookType},
	}, {
		Name: "automationAccounts/schedules", Title: "Schedules", Limit: 100,
		NamePattern: name(`^[^<>*%&:\\?.+/#\x00-\x20]([^<>*%&:\\?.+/#\x00-\x1f]{0,126}[^<>*%&:\\?.+/#\x00-\x20])?$`),
		Generate:    map[string]any{"properties.creationTime": "$created", "properties.lastModifiedTime": "$now"},
		Check:       checkSchedule,
		Form:        []string{"properties.startTime", "properties.frequency", "properties.interval", "properties.timeZone"},
		Defaults:    map[string]any{"properties.startTime": "2099-01-01T09:00:00Z", "properties.frequency": "Day", "properties.interval": int64(1), "properties.timeZone": "UTC"},
	}},
	Bindings: automationBindings(),
	Bounds: []string{
		"Python 3 runbooks run in the isolated interpreter of the simulator, one job at a time and for at most 30 seconds, without packages, network, files or credentials.",
		"The text of a runbook, its draft, its publication, its jobs with their output and the links of schedules to runbooks work; a job keeps the text with which it was created.",
		"Schedules start published runbooks by the clock of the simulator; the time zone needs an IANA name. A time that passed while the simulator was off leads to one job.",
		"PowerShell, graphical runbooks, content links, webhooks, Hybrid Runbook Workers, modules, variables, credentials, certificates, connections, access keys and suspended jobs are refused or not implemented (HTTP 501).",
	},
}

// RunbookType is the one type of runbooks that runs.
const RunbookType = "Python3"

func automationBindings() []Binding {
	list := standard("automationAccounts", "AutomationAccount_CreateOrUpdate", "AutomationAccount_Get", "AutomationAccount_Update", "AutomationAccount_Delete",
		"AutomationAccount_ListByResourceGroup", "AutomationAccount_List", nil)
	for kind, operation := range map[string]string{"runbooks": "Runbook", "schedules": "Schedule"} {
		for role, id := range map[Kind]string{Put: "CreateOrUpdate", Get: "Get", Patch: "Update", Delete: "Delete", List: "ListByAutomationAccount"} {
			list = append(list, Binding{Operation: operation + "_" + id, Kind: role, Type: "automationAccounts/" + kind})
		}
	}
	for _, id := range []string{"Runbook_GetContent", "Runbook_Publish", "RunbookDraft_Get", "RunbookDraft_GetContent", "RunbookDraft_ReplaceContent", "RunbookDraft_UndoEdit"} {
		list = append(list, Binding{Operation: id, Kind: Action, Type: "automationAccounts/runbooks"})
	}
	for _, id := range []string{"Job_Create", "Job_Get", "Job_GetOutput", "Job_GetRunbookContent", "Job_ListByAutomationAccount", "Job_Stop", "JobStream_Get", "JobStream_ListByJob"} {
		list = append(list, Binding{Operation: id, Kind: Action, Type: "automationAccounts"})
	}
	for _, id := range []string{"JobSchedule_Create", "JobSchedule_Get", "JobSchedule_Delete", "JobSchedule_ListByAutomationAccount"} {
		list = append(list, Binding{Operation: id, Kind: Action, Type: "automationAccounts"})
	}
	return list
}

func checkRunbook(c *Change) error {
	if text(c.Document, "properties.runbookType") != RunbookType {
		return refuse("Member 'properties.runbookType' must be %s: other runbooks do not run in the simulator.", RunbookType)
	}
	if c.Previous == nil {
		at := text(c.Document, "properties.creationTime")
		assign(c.Document, "properties.state", "New")
		assign(c.Document, "properties.draft", map[string]any{"inEdit": true, "creationTime": at, "lastModifiedTime": at})
	} else {
		keep(c, "state", "draft")
	}
	if text(c.Document, "location") == "" {
		assign(c.Document, "location", text(c.Parent, "location"))
	}
	return nil
}

// keep takes properties from the stored document, whatever the caller sent.
func keep(c *Change, members ...string) {
	properties, _ := c.Document["properties"].(map[string]any)
	stored, _ := c.Previous["properties"].(map[string]any)
	for _, member := range members {
		delete(properties, member)
		if value, there := stored[member]; there {
			properties[member] = value
		}
	}
}

// timing are the properties that say when a schedule runs.
var timing = []string{"startTime", "expiryTime", "frequency", "interval", "timeZone", "advancedSchedule"}

func checkSchedule(c *Change) error {
	properties, _ := c.Document["properties"].(map[string]any)
	if text(properties, "timeZone") == "" {
		properties["timeZone"] = "UTC"
	}
	rule, err := recurrence.Parse(properties)
	if err != nil {
		return refuse("The schedule cannot be used: %s.", err)
	}
	if text(properties, "expiryTime") == "" {
		properties["expiryTime"] = recurrence.Forever
	}
	stored, _ := c.Previous["properties"].(map[string]any)
	same := c.Previous != nil
	for _, member := range timing {
		same = same && equalJSON(properties[member], stored[member])
	}
	if !same && !rule.Start.After(c.Now) {
		return refuse("Member 'properties.startTime' must be in the future.")
	}
	enabled, given := properties["isEnabled"].(bool)
	was, had := stored["isEnabled"].(bool)
	if !given {
		enabled = was || !had
	}
	properties["isEnabled"] = enabled
	if same && enabled && was {
		// The next time stays, also when it has come and its job has not started.
		keep(c, "nextRun", "nextRunOffsetMinutes", "startTimeOffsetMinutes", "expiryTimeOffsetMinutes")
		return nil
	}
	_, properties["startTimeOffsetMinutes"] = offset(rule.Start)
	_, properties["expiryTimeOffsetMinutes"] = offset(rule.End)
	next := time.Time{}
	if enabled {
		next = rule.Next(c.Now)
	}
	SetNextRun(c.Document, next)
	return nil
}

// SetNextRun stores the next time of a schedule in its document. The zero time
// says that there is none.
func SetNextRun(document map[string]any, next time.Time) {
	properties, _ := document["properties"].(map[string]any)
	if properties == nil {
		return
	}
	delete(properties, "nextRun")
	delete(properties, "nextRunOffsetMinutes")
	if !next.IsZero() {
		properties["nextRun"], properties["nextRunOffsetMinutes"] = offset(next)
	}
}

// offset shows a time with its distance from UTC, as schedules do.
func offset(t time.Time) (string, float64) {
	_, seconds := t.Zone()
	return t.Format(time.RFC3339Nano), float64(seconds) / 60
}
