package arm

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/expression"
)

// function returns the functions that read the deployment. The rest of the
// template language is expression.TemplateLibrary.
func (d *deployment) function(name string, at *site) *expression.Function {
	call := func(low, high int, f func(args []any) (any, error)) *expression.Function {
		return &expression.Function{Min: low, Max: high, Call: func(_ *expression.Scope, args []any) (any, error) { return f(args) }}
	}
	switch name {
	case "parameters":
		return d.byName(func(name, shown string) (any, error) { return d.parameter(name, shown, at) })
	case "variables":
		return d.byName(func(name, shown string) (any, error) { return d.variable(name, shown, at) })
	case "copyindex":
		return call(0, 2, func(args []any) (any, error) { return copyIndex(args, at) })
	case "deployment":
		return call(0, 0, func([]any) (any, error) {
			if err := d.budget.Step(len(d.parameters)); err != nil {
				return nil, err
			}
			return d.self(), nil
		})
	case "environment":
		return call(0, 0, func([]any) (any, error) { return publicCloud, nil })
	case "subscription":
		return call(0, 0, func([]any) (any, error) {
			return map[string]any{"id": d.q.subscriptionKey(), "subscriptionId": d.q.e.cfg.Subscription, "tenantId": d.q.e.cfg.Tenant, "displayName": d.q.e.cfg.Environment}, nil
		})
	case "resourcegroup":
		return call(0, 0, func([]any) (any, error) { return d.group, nil })
	case "resourceid":
		return call(2, -1, func(args []any) (any, error) { return d.resourceID(args) })
	case "subscriptionresourceid":
		return call(2, -1, func(args []any) (any, error) {
			scope := []string{d.q.subscriptionKey()}
			if first, _ := args[0].(string); !strings.Contains(first, "/") {
				scope, args = []string{"/subscriptions", first}, args[1:]
			}
			return d.joinID(args, scope...)
		})
	case "tenantresourceid":
		return call(2, -1, func(args []any) (any, error) { return d.joinID(args, "") })
	case "extensionresourceid":
		return call(3, -1, func(args []any) (any, error) {
			scope, _ := args[0].(string)
			return d.joinID(args[1:], strings.TrimSuffix(scope, "/"))
		})
	case "reference":
		return call(1, 3, func(args []any) (any, error) { return d.reference(args, at) })
	case "references":
		return call(1, 2, func(args []any) (any, error) { return d.references(args, at) })
	case "utcnow":
		return call(0, 1, func(args []any) (any, error) {
			if !at.defaults {
				return nil, expression.Errorf("The template function 'utcNow' is only allowed in the default value of a parameter.")
			}
			format := "yyyyMMddTHHmmssZ"
			if len(args) == 1 {
				format, _ = args[0].(string)
			}
			return expression.FormatDate(d.q.now, format)
		})
	case "newguid":
		return call(0, 0, func([]any) (any, error) {
			if !at.defaults {
				return nil, expression.Errorf("The template function 'newGuid' is only allowed in the default value of a parameter.")
			}
			return newUUID(), nil
		})
	}
	if f := d.functions[name]; f != nil && at.private == nil {
		return call(len(f.parameters), len(f.parameters), func(args []any) (any, error) { return d.user(name, f, args) })
	}
	if strings.HasPrefix(name, "list") {
		return call(0, -1, func([]any) (any, error) {
			return nil, expression.Errorf("The template function '%s' would return keys or secrets, which the simulator does not have.", name)
		})
	}
	return nil
}

func argument(value any, what string) (string, error) {
	text, ok := value.(string)
	if !ok {
		return "", expression.Errorf("The %s must be a string.", what)
	}
	return text, nil
}

// byName adapts parameters() and variables(), whose errors repeat the name
// only when the expression spells it out.
func (d *deployment) byName(f func(name, shown string) (any, error)) *expression.Function {
	return &expression.Function{Min: 1, Max: 1, Lazy: func(s *expression.Scope, args []*expression.Node) (any, error) {
		value, err := s.Eval(args[0])
		if err != nil {
			return nil, err
		}
		name, err := argument(value, "name of a parameter or variable")
		if err != nil {
			return nil, err
		}
		if err := s.Budget.Grow(len(name)); err != nil {
			return nil, err
		}
		return f(strings.ToLower(name), args[0].Shown())
	}}
}

func (d *deployment) parameter(name, shown string, at *site) (any, error) {
	if at.private != nil {
		if found, ok := at.private[name]; ok {
			return found, nil
		}
	} else if p, ok := d.parameters[name]; ok {
		d.secret = d.secret || p.secure
		return p.value, nil
	}
	return nil, expression.Errorf("The template parameter '%s' is not found. Please see https://aka.ms/arm-syntax-parameters for usage details.", shown)
}

// variable evaluates a variable on its first use.
func (d *deployment) variable(name, shown string, at *site) (any, error) {
	v := d.variables[name]
	if v == nil || at.private != nil || at.defaults {
		return nil, expression.Errorf("The template variable '%s' is not found. Please see https://aka.ms/arm-syntax-variables for usage details.", shown)
	}
	if v.busy {
		return nil, expression.Errorf("The template variable '%s' refers to itself.", shown)
	}
	if !v.done {
		outer := d.secret
		d.secret, v.busy = false, true
		var err error
		if v.loop != nil {
			v.result, err = d.loop(name, v.loop, &site{static: true})
		} else {
			v.result, err = d.evaluate(v.value, &site{static: true})
		}
		v.secret, v.busy = d.secret, false
		d.secret = outer
		if err != nil {
			return nil, err
		}
		v.done = true
	}
	d.secret = d.secret || v.secret
	return v.result, nil
}

func (d *deployment) user(name string, f *userFunction, args []any) (any, error) {
	private := map[string]any{}
	for i, parameter := range f.parameters {
		if !matches(f.kinds[i], args[i]) {
			return nil, expression.Errorf("The parameter '%s' of the function '%s' must be of type '%s'.", parameter, name, f.kinds[i])
		}
		private[strings.ToLower(parameter)] = args[i]
	}
	value, err := d.evaluate(f.output, &site{static: true, private: private})
	if err == nil && !matches(f.kind, value) {
		err = expression.Errorf("The function '%s' must return a value of type '%s'.", name, f.kind)
	}
	return value, err
}

func copyIndex(args []any, at *site) (any, error) {
	loop, offset := at.loop, int64(0)
	if len(args) > 0 {
		if name, ok := args[0].(string); ok {
			loop, args = strings.ToLower(name), args[1:]
		}
	}
	if len(args) > 1 {
		return nil, expression.Errorf("The template function 'copyIndex' accepts a loop name and an offset.")
	}
	if len(args) == 1 {
		n, ok := args[0].(int64)
		if !ok || n < 0 {
			return nil, expression.Errorf("The offset of the template function 'copyIndex' must be a non-negative integer.")
		}
		offset = n
	}
	index, ok := at.copies[loop]
	if !ok {
		return nil, expression.Errorf("The template function 'copyIndex' is not expected at this location. The function can only be used in a resource with copy specified. Please see https://aka.ms/arm-copy for usage details.")
	}
	return index + offset, nil
}

// self is the value of deployment().
func (d *deployment) self() map[string]any {
	parameters := map[string]any{}
	for _, p := range d.parameters {
		parameters[p.name] = p.output()
	}
	return map[string]any{"name": d.name, "properties": map[string]any{"template": d.public, "templateHash": d.hash, "parameters": parameters, "mode": d.mode, "provisioningState": "Accepted"}}
}

// joinID appends "/providers/<type>/<name>..." to the scope with the names
// interleaved. It pays for the text before it builds any of it.
func (d *deployment) joinID(args []any, scope ...string) (any, error) {
	texts, size := make([]string, len(args)), 0
	for i, what := 0, "resource type"; i < len(args); i, what = i+1, "resource name" {
		var err error
		if texts[i], err = argument(args[i], what); err != nil {
			return nil, err
		}
		size += len(texts[i])
	}
	for _, part := range scope {
		size += len(part)
	}
	if err := d.budget.Grow(size); err != nil {
		return nil, err
	}
	if names := strings.Count(texts[0], "/"); names != len(args)-1 || names == 0 {
		return nil, expression.Errorf("Unable to evaluate template language function 'resourceId': the type requires '%d' resource name argument(s). Please see https://aka.ms/arm-functions-resource#resourceid for usage details.", max(names, 1))
	}
	parts := strings.Split(texts[0], "/")
	id := append(slices.Clone(scope), "providers", parts[0])
	for i, part := range parts[1:] {
		id = append(id, part, texts[i+1])
	}
	return strings.Join(id, "/"), nil
}

// resourceID is resourceId([subscriptionId], [resourceGroupName], type, names...).
func (d *deployment) resourceID(args []any) (any, error) {
	scope := []string{d.q.subscriptionKey(), "resourceGroups", fmt.Sprint(d.group["name"])}
	lead := 0
	for lead < min(2, len(args)-1) {
		if text, _ := args[lead].(string); strings.Contains(text, "/") {
			break
		}
		lead++
	}
	if lead == 2 {
		id, err := argument(args[0], "subscription ID")
		if err != nil {
			return nil, err
		}
		scope = []string{"/subscriptions", id, "resourceGroups", ""}
	}
	if lead > 0 {
		name, err := argument(args[lead-1], "resource group name")
		if err != nil {
			return nil, err
		}
		scope[len(scope)-1] = name
	}
	return d.joinID(args[lead:], scope...)
}

// target finds the resource that reference() names and the api-version it
// was declared with in this template.
func (d *deployment) target(name string) (id, version string, err error) {
	found, err := d.named(name)
	if err != nil {
		return "", "", err
	}
	var live []*planned
	for _, i := range found {
		if !d.resources[i].skipped {
			live = append(live, d.resources[i])
		}
	}
	switch {
	case len(live) == 1:
		return live[0].id, live[0].version, nil
	case len(live) > 1:
		return "", "", expression.Errorf("The template function 'reference' names more than one resource of the template.")
	case strings.HasPrefix(name, "/"):
		return name, "", nil
	case len(found) > 0:
		return d.resources[found[0]].id, d.resources[found[0]].version, nil
	}
	return "", "", expression.Errorf("The template function 'reference' names a resource that is not defined in the template. Please see https://aka.ms/arm-syntax-resources for usage details.")
}

// reference reads the current state of a resource. Before the deployment
// runs it defers the whole expression.
func (d *deployment) reference(args []any, at *site) (any, error) {
	name, err := argument(args[0], "resource name or identifier")
	if err != nil {
		return nil, err
	}
	if at.static {
		return nil, expression.Errorf("The template function 'reference' is not expected at this location. Please see https://aka.ms/arm-functions for usage details.")
	}
	if !d.running {
		return nil, errDeferred
	}
	id, version, err := d.target(name)
	if err != nil {
		return nil, err
	}
	if len(args) > 1 && args[1] != nil {
		if version, err = argument(args[1], "api-version"); err != nil {
			return nil, err
		}
	}
	full := false
	if len(args) == 3 {
		mode, _ := args[2].(string)
		if full = strings.EqualFold(mode, "Full"); !full && !strings.EqualFold(mode, "Properties") {
			return nil, expression.Errorf("The third argument of the template function 'reference' must be 'Full'.")
		}
	}
	if version == "" {
		return nil, expression.Errorf("The template function 'reference' needs an api-version for a resource that this template does not deploy.")
	}
	return d.read(id, version, full)
}

// read returns the state of a resource. One body reads each resource once, so
// repeating reference() costs no more than any other function.
func (d *deployment) read(id, version string, full bool) (any, error) {
	key, kind, ok := d.q.parseID(id)
	rt := d.q.e.types[kind]
	if !ok || rt == nil {
		return nil, fail(404, "ResourceNotFound", "The template function 'reference' names a resource that was not found in this subscription.")
	}
	if rt.provider.spec.APIVersion != version {
		return nil, fail(400, "NoRegisteredProviderFound", "No registered resource provider found for the api-version that the template function 'reference' asks for and the type '%s'. The supported api-versions are '%s'.", rt.full, rt.provider.spec.APIVersion)
	}
	if d.pending[key] {
		return nil, errPending
	}
	found, ok := d.seen[key]
	if !ok {
		if found, ok = d.rehearsed[key]; !ok {
			var err error
			if found, err = d.stored(rt, id); errors.Is(err, sql.ErrNoRows) {
				return nil, fail(404, "ResourceNotFound", "The resource of type '%s' that the template function 'reference' names was not found. For more details please go to https://aka.ms/ARMResourceNotFoundFix", rt.full)
			} else if err != nil {
				return nil, err
			}
		}
		if err := d.budget.Grow(found.Size); err != nil {
			return nil, err
		}
		d.seen[key] = found
	}
	if !full {
		properties, _ := found.Document["properties"].(map[string]any)
		if properties == nil {
			properties = map[string]any{}
		}
		return properties, nil
	}
	out := map[string]any{"apiVersion": version, "resourceId": found.ID, "subscriptionId": d.q.e.cfg.Subscription, "resourceGroupName": splitPath(found.ID)[3]}
	for name, value := range found.Document {
		if !equalsAny(name, "id", "name", "type") {
			out[name] = value
		}
	}
	return out, d.budget.Step(len(out))
}

// stored reads the resource with an ID that parseID accepted.
func (d *deployment) stored(rt *boundType, id string) (row, error) {
	tx, err := d.q.e.store.db.Begin()
	if err != nil {
		return row{}, err
	}
	defer tx.Rollback()
	parts := splitPath(id)
	if rt.group {
		return find(tx, strings.ToLower(id))
	}
	var names []string
	for i := 7; i < len(parts); i += 2 {
		names = append(names, parts[i])
	}
	q := &request{e: d.q.e, b: &bound{provider: rt.provider, rt: rt}, r: d.q.r, subject: d.q.subject, group: parts[3], names: names, now: d.q.now}
	return q.current(tx)
}

// references reads every instance of a resource loop by its symbolic name.
func (d *deployment) references(args []any, at *site) (any, error) {
	name, err := argument(args[0], "symbolic name")
	if err != nil {
		return nil, err
	}
	if at.static || !d.symbolic {
		return nil, expression.Errorf("The template function 'references' needs languageVersion 2.0 and is not expected at this location.")
	}
	if !d.running {
		return nil, errDeferred
	}
	mode := ""
	if len(args) == 2 {
		mode, _ = args[1].(string)
	}
	found, err := d.named(name)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, i := range found {
		p := d.resources[i]
		if !strings.EqualFold(p.symbol, name) || p.skipped {
			continue
		}
		value, err := d.read(p.id, p.version, strings.EqualFold(mode, "Full"))
		if err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, nil
}

// publicCloud is the documented value of environment() in global Azure. The
// simulator never contacts these addresses.
var publicCloud = map[string]any{
	"name": "AzureCloud", "gallery": "https://gallery.azure.com/", "graph": "https://graph.windows.net/", "portal": "https://portal.azure.com",
	"graphAudience": "https://graph.windows.net/", "activeDirectoryDataLake": "https://datalake.azure.net/", "batch": "https://batch.core.windows.net/",
	"media": "https://rest.media.azure.net", "sqlManagement": "https://management.core.windows.net:8443/", "resourceManager": "https://management.azure.com/",
	"vmImageAliasDoc": "https://raw.githubusercontent.com/Azure/azure-rest-api-specs/master/arm-compute/quickstart-templates/aliases.json",
	"authentication": map[string]any{"loginEndpoint": "https://login.microsoftonline.com/", "tenant": "common", "identityProvider": "AAD",
		"audiences": []any{"https://management.core.windows.net/", "https://management.azure.com/"}},
	"suffixes": map[string]any{"acrLoginServer": ".azurecr.io", "azureDatalakeAnalyticsCatalogAndJob": "azuredatalakeanalytics.net",
		"azureDatalakeStoreFileSystem": "azuredatalakestore.net", "azureFrontDoorEndpointSuffix": "azurefd.net", "keyvaultDns": ".vault.azure.net",
		"sqlServerHostname": ".database.windows.net", "storage": "core.windows.net"},
}

// isoDuration writes a duration as ARM does, such as PT1.5S.
func isoDuration(d time.Duration) string {
	return "PT" + strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + "S"
}
