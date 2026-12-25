package functions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
)

// maxAnswer is the longest work for one request. The server cuts it after 30
// seconds, and the answer must be on its way by then.
const maxAnswer = 25 * time.Second

// manage follows the function apps of the resource catalog and serves the
// operations below them.
func (e *Engine) manage() error {
	err := e.cfg.Catalog.After(ResourceType, e.written)
	for operation, do := range map[string]func(*arm.Call) (int, any, error){
		"Start":                     func(c *arm.Call) (int, any, error) { return e.state(c, "Running") },
		"Stop":                      func(c *arm.Call) (int, any, error) { return e.state(c, "Stopped") },
		"Restart":                   func(c *arm.Call) (int, any, error) { return http.StatusOK, nil, e.reload(c) },
		"SyncFunctionTriggers":      e.sync,
		"UpdateApplicationSettings": e.putSettings,
		"ListApplicationSettings":   e.getSettings,
		"GetConfiguration":          e.getConfiguration,
		"ListFunctions":             e.listFunctions,
		"GetFunction":               e.getFunction,
		"ListDeployments":           e.listDeployments,
		"GetDeployment":             e.getDeployment,
	} {
		err = errors.Join(err, e.cfg.Catalog.Serve("Microsoft.Web/WebApps_"+operation, do))
	}
	return err
}

// written keeps what the resource catalog does not store of a function app: its
// app settings and its site configuration. As in Azure, a request that leaves
// them out keeps them.
func (e *Engine) written(tx *sql.Tx, w arm.Written) error {
	properties, _ := w.Document["properties"].(map[string]any)
	if plan, _ := properties["serverFarmId"].(string); plan != "" {
		found, err := e.cfg.Catalog.Lookup(tx, plan)
		if err != nil {
			return err
		}
		if of, _ := found["properties"].(map[string]any); of["reserved"] != true {
			return refuse("The plan of the app is for Windows. A plan for Python has the kind linux and properties.reserved true.")
		}
	}
	if w.Created {
		if _, err := tx.Exec("INSERT INTO azure_function_apps(app) VALUES(?)", w.Key); err != nil {
			return err
		}
	}
	requested, _ := w.Request["properties"].(map[string]any)
	given, _ := requested["siteConfig"].(map[string]any)
	if len(given) == 0 {
		return nil
	}
	var stored string
	if err := tx.QueryRow("SELECT config FROM azure_function_apps WHERE app=?", w.Key).Scan(&stored); err != nil {
		return err
	}
	config := map[string]any{}
	if err := json.Unmarshal([]byte(stored), &config); err != nil {
		return err
	}
	for member, value := range given {
		if member != "appSettings" && value != nil {
			config[member] = value
		}
	}
	if _, err := tx.Exec("UPDATE azure_function_apps SET config=? WHERE app=?", encode(config), w.Key); err != nil {
		return err
	}
	list, there := given["appSettings"].([]any)
	if !there {
		return nil
	}
	if len(list) > maxSettings {
		return refuse("An app has at most %d app settings in the simulator.", maxSettings)
	}
	settings := map[string]string{}
	for _, one := range list {
		pair, _ := one.(map[string]any)
		name, _ := pair["name"].(string)
		value, _ := pair["value"].(string)
		if _, twice := settings[name]; twice || name == "" {
			return refuse("Every app setting needs a name of its own.")
		}
		settings[name] = value
	}
	return replaceSettings(tx, w.Key, settings)
}

// replaceSettings stores the app settings. The functions are read again before
// the next call, because the code sees the new settings when it loads.
func replaceSettings(tx *sql.Tx, key string, settings map[string]string) error {
	if err := checkSettings(settings); err != nil {
		return err
	}
	data := encode(settings)
	_, err := tx.Exec("UPDATE azure_function_apps SET settings=?1,generation=generation+1,stale=(code IS NOT NULL) WHERE app=?2 AND settings<>?1", data, key)
	return err
}

func (e *Engine) state(c *arm.Call, state string) (int, any, error) {
	return http.StatusOK, nil, e.within(c.Context, func(tx *sql.Tx) error {
		return e.cfg.Catalog.Edit(tx, c.Key, func(document map[string]any) {
			if properties, ok := document["properties"].(map[string]any); ok {
				properties["state"] = state
			}
		})
	})
}

// reload has the functions of the app read again before the next call.
func (e *Engine) reload(c *arm.Call) error {
	return e.within(c.Context, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE azure_function_apps SET generation=generation+1,stale=(code IS NOT NULL) WHERE app=?", c.Key)
		return err
	})
}

func (e *Engine) sync(c *arm.Call) (int, any, error) {
	if err := e.reload(c); err != nil {
		return 0, nil, err
	}
	_, err := e.loaded(c)
	return http.StatusNoContent, nil, err
}

func (e *Engine) putSettings(c *arm.Call) (int, any, error) {
	given, _ := c.Body["properties"].(map[string]any)
	if len(given) > maxSettings {
		return 0, nil, refuse("An app has at most %d app settings in the simulator.", maxSettings)
	}
	settings := map[string]string{}
	for name, value := range given {
		settings[name], _ = value.(string)
	}
	err := e.within(c.Context, func(tx *sql.Tx) error { return replaceSettings(tx, c.Key, settings) })
	return http.StatusOK, child(c, "config", "appsettings", settings), err
}

func (e *Engine) getSettings(c *arm.Call) (int, any, error) {
	a, err := e.stored(c)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, child(c, "config", "appsettings", a.settings), nil
}

func (e *Engine) getConfiguration(c *arm.Call) (int, any, error) {
	var stored string
	config := map[string]any{}
	err := e.within(c.Context, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT config FROM azure_function_apps WHERE app=?", c.Key).Scan(&stored)
	})
	if err == nil {
		err = json.Unmarshal([]byte(stored), &config)
	}
	return http.StatusOK, child(c, "config", "web", config), err
}

// stored reads the app of a call as it is.
func (e *Engine) stored(c *arm.Call) (a *app, err error) {
	err = e.within(c.Context, func(tx *sql.Tx) error {
		a, err = load(tx, c.Key, c.Document)
		return err
	})
	return a, err
}

// loaded reads the app of a call with its functions, which can need a run. An
// app that cannot start has none.
func (e *Engine) loaded(c *arm.Call) (*app, error) {
	ctx, cancel := context.WithTimeout(c.Context, maxAnswer)
	defer cancel()
	name, _ := c.Document["name"].(string)
	a, err := e.ready(ctx, name)
	var known *failure
	switch {
	case errors.As(err, &known):
		return nil, arm.Refuse(known.status, "BadRequest", "%s", known.message)
	case err != nil:
		return nil, err
	case a.problem != "":
		return nil, arm.Refuse(400, "BadRequest", "The host of the app cannot start. %s", a.problem)
	}
	return a, nil
}

func (e *Engine) listFunctions(c *arm.Call) (int, any, error) {
	a, err := e.loaded(c)
	if err != nil {
		return 0, nil, err
	}
	list := []any{}
	for _, f := range a.functions {
		list = append(list, a.envelope(c, f))
	}
	return http.StatusOK, map[string]any{"value": list}, nil
}

func (e *Engine) getFunction(c *arm.Call) (int, any, error) {
	a, err := e.loaded(c)
	if err != nil {
		return 0, nil, err
	}
	f := a.function(c.Values["functionName"])
	if f == nil {
		return 0, nil, arm.Refuse(404, "NotFound", "Function '%.200s' was not found.", c.Values["functionName"])
	}
	return http.StatusOK, a.envelope(c, f), nil
}

// envelope shows a function. The addresses of the admin API are left out,
// because that API needs a master key, which does not exist here.
func (a *app) envelope(c *arm.Call, f *function) map[string]any {
	properties := map[string]any{"language": "python", "isDisabled": a.disabled(f),
		"config": map[string]any{"scriptFile": f.Script, "entryPoint": f.Entry, "bindings": f.Bindings}}
	if f.kind() == "httpTrigger" {
		properties["invoke_url_template"] = "https://" + a.host() + siteDomain + "/" + a.address(f)
	}
	return child(c, "functions", f.Name, properties)
}

func (e *Engine) deployments(c *arm.Call) (list []deployment, err error) {
	err = e.within(c.Context, func(tx *sql.Tx) error {
		list, err = deployments(tx, c.Key)
		return err
	})
	return list, err
}

func (e *Engine) listDeployments(c *arm.Call) (int, any, error) {
	found, err := e.deployments(c)
	list := []any{}
	for _, d := range found {
		list = append(list, child(c, "deployments", d.ID, d.properties()))
	}
	return http.StatusOK, map[string]any{"value": list}, err
}

func (e *Engine) getDeployment(c *arm.Call) (int, any, error) {
	found, err := e.deployments(c)
	if err != nil {
		return 0, nil, err
	}
	for _, d := range found {
		if strings.EqualFold(d.ID, c.Values["id"]) {
			return http.StatusOK, child(c, "deployments", d.ID, d.properties()), nil
		}
	}
	return 0, nil, arm.Refuse(404, "NotFound", "Deployment '%.200s' was not found.", c.Values["id"])
}

// The status of a deployment that succeeded. A package that is refused leaves
// no deployment.
const deployed = 4

// properties are the members that the resource manager and the deployment
// service show alike.
func (d deployment) properties() map[string]any {
	return map[string]any{"status": deployed, "active": d.Active, "author": "N/A", "author_email": "N/A", "deployer": "ZipDeploy",
		"message": "Created via a push deployment", "start_time": moment(d.Started), "end_time": moment(d.Ended)}
}

func moment(milliseconds int64) string {
	return time.UnixMilli(milliseconds).UTC().Format("2006-01-02T15:04:05.000Z")
}

// child shows a resource below the app of a call.
func child(c *arm.Call, kind, name string, properties any) map[string]any {
	site, _ := c.Document["id"].(string)
	parent, _ := c.Document["name"].(string)
	if kind != "config" {
		parent += "/" + name
	} else if name == "appsettings" {
		parent = name
	}
	if settings, ok := properties.(map[string]string); ok {
		properties = maps.Clone(settings)
	}
	return map[string]any{"id": site + "/" + kind + "/" + name, "name": parent, "type": ResourceType + "/" + kind, "location": c.Document["location"], "properties": properties}
}
