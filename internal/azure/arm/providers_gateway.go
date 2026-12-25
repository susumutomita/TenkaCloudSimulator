package arm

import (
	"net/netip"
	"net/url"
	"strings"
)

// Reviewed bounded specification of Application Gateway and of the Web
// Application Firewall policies for it.

const (
	gatewayType   = "Microsoft.Network/applicationGateways"
	wafPolicyType = "Microsoft.Network/ApplicationGatewayWebApplicationFirewallPolicies"

	subnetReserved = "SubnetCannotBeShared"
	wafPolicyInUse = "InUseFirewallPolicyCannotBeDeleted"
)

var (
	wafPolicyName = name(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,126}[A-Za-z0-9_])?$`)
	// The documentation allows a wildcard only at the end of a path.
	pathPattern   = name(`^/[^*?#]*\*?$`)
	vaultSecretID = name(`^https://[A-Za-z0-9-]{3,24}\.vault\.azure\.net/secrets/[A-Za-z0-9-]{1,127}(/[0-9a-f]{32})?/?$`)
)

var gatewayTypes = []*ResourceType{
	{Name: "applicationGateways", Title: "Application gateways", Limit: 50, NamePattern: networkName,
		Generate: map[string]any{"properties.resourceGuid": "$uuid"},
		Unsupported: map[string]string{
			"properties.authenticationCertificates":                                             "they belong to the retired v1 SKUs.",
			"properties.trustedRootCertificates":                                                "certificates are not stored.",
			"properties.trustedClientCertificates":                                              "certificates are not stored.",
			"properties.sslProfiles":                                                            "client certificates are not simulated.",
			"properties.backendSettingsCollection":                                              "the TCP and TLS proxy is not simulated.",
			"properties.listeners":                                                              "the TCP and TLS proxy is not simulated.",
			"properties.routingRules":                                                           "the TCP and TLS proxy is not simulated.",
			"properties.advancedRoutingMaps":                                                    "advanced routing is not simulated.",
			"properties.advancedRoutingConditionSets":                                           "advanced routing is not simulated.",
			"properties.loadDistributionPolicies":                                               "load distribution policies are not simulated.",
			"properties.entraJWTValidationConfigs":                                              "Microsoft Entra ID is not simulated.",
			"properties.privateLinkConfigurations":                                              "private connections to an application gateway are not simulated.",
			"properties.webApplicationFirewallConfiguration":                                    "write the settings in a Web Application Firewall policy.",
			"properties.reservedCapacity":                                                       "it belongs to the Basic SKUs, which are not simulated.",
			"properties.sslCertificates[].properties.hsm":                                       "managed HSMs are not simulated.",
			"properties.frontendIPConfigurations[].properties.privateLinkConfiguration":         "private connections to an application gateway are not simulated.",
			"properties.httpListeners[].properties.sslProfile":                                  "client certificates are not simulated.",
			"properties.backendHttpSettingsCollection[].properties.authenticationCertificates":  "they belong to the retired v1 SKUs.",
			"properties.backendHttpSettingsCollection[].properties.trustedRootCertificates":     "certificates are not stored.",
			"properties.requestRoutingRules[].properties.advancedRoutingMap":                    "advanced routing is not simulated.",
			"properties.requestRoutingRules[].properties.loadDistributionPolicy":                "load distribution policies are not simulated.",
			"properties.requestRoutingRules[].properties.entraJWTValidationConfig":              "Microsoft Entra ID is not simulated.",
			"properties.requestRoutingRules[].properties.authConfigs":                           "Microsoft Entra ID is not simulated.",
			"properties.urlPathMaps[].properties.defaultLoadDistributionPolicy":                 "load distribution policies are not simulated.",
			"properties.urlPathMaps[].properties.pathRules[].properties.loadDistributionPolicy": "load distribution policies are not simulated.",
		},
		Secrets: []string{"properties.sslCertificates[].properties.data", "properties.sslCertificates[].properties.password"},
		Refs: []Ref{
			{Path: "properties.gatewayIPConfigurations[].properties.subnet.id", Type: subnetType, InUse: subnetInUse, Dedicated: subnetReserved, Bare: true},
			{Path: "properties.frontendIPConfigurations[].properties.subnet.id", Type: subnetType, InUse: subnetInUse, Dedicated: subnetReserved, Bare: true},
			{Path: "properties.frontendIPConfigurations[].properties.publicIPAddress.id", Type: publicIPType, InUse: publicIPKept, Exclusive: publicIPUsed, Bare: true},
			{Path: "properties.firewallPolicy.id", Type: wafPolicyType, InUse: wafPolicyInUse, Bare: true},
			{Path: "properties.httpListeners[].properties.firewallPolicy.id", Type: wafPolicyType, InUse: wafPolicyInUse, Bare: true},
			{Path: "properties.urlPathMaps[].properties.pathRules[].properties.firewallPolicy.id", Type: wafPolicyType, InUse: wafPolicyInUse, Bare: true},
		},
		Check: gatewayCheck, Form: []string{}},
	{Name: "ApplicationGatewayWebApplicationFirewallPolicies", Title: "WAF policies", Limit: 50, NamePattern: wafPolicyName,
		Derived: map[string]Derive{"properties.applicationGateways": gatewaysWith, "properties.httpListeners": usersOf("httpListeners"), "properties.pathBasedRules": usersOf("pathRules")},
		Check:   wafPolicyCheck, Form: []string{"properties.managedRules.managedRuleSets"},
		Defaults: map[string]any{"properties.managedRules.managedRuleSets": []any{map[string]any{"ruleSetType": "OWASP", "ruleSetVersion": "3.2"}}}},
}

var gatewayBindings = append(
	standard("applicationGateways", "ApplicationGateways_CreateOrUpdate", "ApplicationGateways_Get", "ApplicationGateways_UpdateTags", "ApplicationGateways_Delete", "ApplicationGateways_List", "ApplicationGateways_ListAll", nil),
	standard("ApplicationGatewayWebApplicationFirewallPolicies", "WebApplicationFirewallPolicies_CreateOrUpdate", "WebApplicationFirewallPolicies_Get", "", "WebApplicationFirewallPolicies_Delete", "WebApplicationFirewallPolicies_List", "WebApplicationFirewallPolicies_ListAll", nil)...)

// gatewaysWith derives the gateways that use a policy for all of their sites.
func gatewaysWith(_ *request, db querier, key string) (any, error) {
	list, err := referrers(db, key, strings.ToLower(gatewayType), "")
	if err != nil {
		return nil, err
	}
	var out []any
	for _, gateway := range list {
		if strings.EqualFold(text(gateway, "properties.firewallPolicy.id"), key) {
			out = append(out, map[string]any{"id": gateway["id"]})
		}
	}
	if out == nil {
		return nil, nil
	}
	return out, nil
}

// unused returns the refusal if another resource needs this one.
func (c *Change) unused(refusal error) error {
	used, err := c.Used()
	if err != nil {
		return err
	}
	if used {
		return refusal
	}
	return nil
}

func gatewayCheck(c *Change) error {
	sku := text(c.Document, "properties.sku.name")
	if !equalsAny(sku, "Standard_v2", "WAF_v2") {
		return refuse("Member 'properties.sku.name' must be Standard_v2 or WAF_v2; the other SKUs are not simulated.")
	}
	if tier := text(c.Document, "properties.sku.tier"); tier == "" {
		assign(c.Document, "properties.sku.tier", sku)
	} else if tier != sku {
		return unsuitable("Member 'properties.sku.tier' must be the same as 'properties.sku.name'.")
	}
	if err := gatewayCapacity(c); err != nil {
		return err
	}
	if err := gatewayPolicies(c, sku == "WAF_v2"); err != nil {
		return err
	}
	p := c.parts()
	if err := gatewayAddresses(c, p); err != nil {
		return err
	}
	if err := gatewayBackends(c, p); err != nil {
		return err
	}
	if err := gatewayListeners(c, p); err != nil {
		return err
	}
	return gatewayRules(c, p)
}

func gatewayCapacity(c *Change) error {
	capacity, manual := number(c.Document, "properties.sku.capacity")
	low, automatic := number(c.Document, "properties.autoscaleConfiguration.minCapacity")
	if manual == automatic {
		return unsuitable("An application gateway needs either a capacity in the SKU or an autoscaleConfiguration.")
	}
	if manual && (capacity < 1 || capacity > 125) {
		return unsuitable("Member 'properties.sku.capacity' must be between 1 and 125.")
	}
	high, limited := number(c.Document, "properties.autoscaleConfiguration.maxCapacity")
	if low > 100 || limited && (high > 125 || high < low) {
		return unsuitable("The autoscaleConfiguration needs a minCapacity of at most 100, and a maxCapacity from it to 125.")
	}
	return nil
}

// gatewayPolicies allows policies only for the SKU that has a firewall. A
// firewall that once had a policy always has one.
func gatewayPolicies(c *Change, firewall bool) error {
	policy := text(c.Document, "properties.firewallPolicy.id")
	if !firewall {
		for _, path := range []string{"properties.firewallPolicy.id", "properties.httpListeners[].properties.firewallPolicy.id", "properties.urlPathMaps[].properties.pathRules[].properties.firewallPolicy.id"} {
			if len(collect(c.Document, splitRef(path))) > 0 {
				return unsuitable("Only an application gateway with the SKU WAF_v2 can use a Web Application Firewall policy.")
			}
		}
		return nil
	}
	if policy == "" && text(c.Previous, "properties.firewallPolicy.id") != "" {
		return unsuitable("The Web Application Firewall policy of an application gateway can be replaced but not taken away.")
	}
	return nil
}

func gatewayAddresses(c *Change, p *parts) error {
	places, err := p.add("gatewayIPConfigurations")
	if err != nil {
		return err
	}
	if len(places) != 1 {
		return unsuitable("An application gateway needs one gatewayIPConfiguration.")
	}
	subnet := text(places[0], "properties.subnet.id")
	if subnet == "" {
		return unsuitable("The gatewayIPConfiguration '%s' needs a subnet.", places[0]["name"])
	}
	// The same rules as for the frontends: the location and the names that
	// belong to other services.
	if err := c.privateAddress(map[string]any{"name": places[0]["name"], "properties": map[string]any{"subnet": map[string]any{"id": subnet}}}); err != nil {
		return err
	}
	frontends, err := p.add("frontendIPConfigurations")
	if err != nil {
		return err
	}
	kinds := map[string]bool{}
	for _, frontend := range frontends {
		address, private := text(frontend, "properties.publicIPAddress.id"), text(frontend, "properties.subnet.id")
		if (address == "") == (private == "") {
			return unsuitable("The frontend '%s' needs either a publicIPAddress or a subnet.", frontend["name"])
		}
		kind := "private"
		if address != "" {
			if err := c.publicAddress(address, "Standard"); err != nil {
				return err
			}
			found, err := c.Resource(address)
			if err != nil {
				return err
			}
			kind = "public " + text(found, "properties.publicIPAddressVersion")
		} else {
			if !strings.EqualFold(private, subnet) {
				return unsuitable("The private frontend '%s' must be in the subnet of the application gateway.", frontend["name"])
			}
			if err := c.privateAddress(frontend); err != nil {
				return err
			}
			static, err := netip.ParseAddr(text(frontend, "properties.privateIPAddress"))
			if err != nil {
				return unsuitable("The private frontend '%s' needs a Static privateIPAddress.", frontend["name"])
			}
			if static.Is6() {
				kind = "private IPv6"
			}
		}
		if kinds[kind] {
			return unsuitable("An application gateway has at most one public and one private frontend for each IP version.")
		}
		kinds[kind] = true
	}
	if len(frontends) == 0 {
		return unsuitable("An application gateway needs a frontendIPConfiguration.")
	}
	ports, err := p.add("frontendPorts")
	if err != nil {
		return err
	}
	taken := map[int64]bool{}
	for _, port := range ports {
		n, _ := number(port, "properties.port")
		if n < 1 || n > 65535 || taken[n] {
			return unsuitable("The frontend port '%s' needs a unique port between 1 and 65535.", port["name"])
		}
		taken[n] = true
	}
	return nil
}

func gatewayBackends(c *Change, p *parts) error {
	pools, err := p.add("backendAddressPools")
	if err != nil {
		return err
	}
	for _, pool := range pools {
		for _, backend := range objects(pool, splitRef("properties.backendAddresses[]")) {
			host, address := text(backend, "fqdn"), text(backend, "ipAddress")
			_, err := netip.ParseAddr(address)
			if (host == "") == (address == "") || address != "" && err != nil || host != "" && !siteName(host, false) {
				return unsuitable("Each backend address of '%s' needs either an fqdn or an ipAddress.", pool["name"])
			}
		}
	}
	probes, err := p.add("probes")
	if err != nil {
		return err
	}
	for _, probe := range probes {
		picked, _ := lookup(probe, "properties.pickHostNameFromBackendHttpSettings")
		if !equalsAny(text(probe, "properties.protocol"), "Http", "Https") || !strings.HasPrefix(text(probe, "properties.path"), "/") || (picked == true) == (text(probe, "properties.host") != "") {
			return unsuitable("The probe '%s' needs the protocol Http or Https, a path that starts with '/', and either a host or pickHostNameFromBackendHttpSettings.", probe["name"])
		}
		for _, bound := range []struct {
			member string
			high   int64
		}{{"interval", 86400}, {"timeout", 86400}, {"unhealthyThreshold", 20}, {"port", 65535}} {
			if err := c.within(probe, "properties."+bound.member, 1, bound.high); err != nil {
				return err
			}
		}
	}
	settings, err := p.add("backendHttpSettingsCollection")
	if err != nil {
		return err
	}
	for _, setting := range settings {
		if _, ok := number(setting, "properties.port"); !ok || !equalsAny(text(setting, "properties.protocol"), "Http", "Https") {
			return unsuitable("The backend HTTP settings '%s' need a port and the protocol Http or Https.", setting["name"])
		}
		if err := c.within(setting, "properties.port", 1, 65535); err != nil {
			return err
		}
		if err := c.within(setting, "properties.requestTimeout", 1, 86400); err != nil {
			return err
		}
		if picked, _ := lookup(setting, "properties.pickHostNameFromBackendAddress"); picked == true && text(setting, "properties.hostName") != "" {
			return unsuitable("The backend HTTP settings '%s' have either a hostName or pickHostNameFromBackendAddress.", setting["name"])
		}
		if _, err := p.target(setting, "probe", "probes"); err != nil {
			return err
		}
	}
	return nil
}

// siteName reports whether a text is a host name, with the wildcards * and ?
// if they are allowed.
func siteName(host string, wildcards bool) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, c := range host {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_' || wildcards && (c == '*' || c == '?')) {
			return false
		}
	}
	return true
}

func gatewayListeners(c *Change, p *parts) error {
	certificates, err := p.add("sslCertificates")
	if err != nil {
		return err
	}
	identities, _ := lookup(c.Document, "identity.userAssignedIdentities")
	assigned, _ := identities.(map[string]any)
	if kind := text(c.Document, "identity.type"); len(assigned) > 1 || kind != "" && !equalsAny(kind, "None", "UserAssigned") {
		return unsuitable("An application gateway uses at most one managed identity, which is user-assigned.")
	}
	for _, certificate := range certificates {
		if len(assigned) == 0 || !vaultSecretID.MatchString(text(certificate, "properties.keyVaultSecretId")) {
			return unsuitable("The certificate '%s' needs a keyVaultSecretId such as https://myvault.vault.azure.net/secrets/mysecret, and the application gateway a user-assigned identity.", certificate["name"])
		}
	}
	listeners, err := p.add("httpListeners")
	if err != nil {
		return err
	}
	protocols, sites := map[string]string{}, map[string]bool{}
	for _, listener := range listeners {
		frontend, err := p.target(listener, "frontendIPConfiguration", "frontendIPConfigurations")
		if err != nil {
			return err
		}
		port, err := p.target(listener, "frontendPort", "frontendPorts")
		if err != nil {
			return err
		}
		certificate, err := p.target(listener, "sslCertificate", "sslCertificates")
		if err != nil {
			return err
		}
		protocol := text(listener, "properties.protocol")
		if frontend == nil || port == nil || !equalsAny(protocol, "Http", "Https") || (protocol == "Https") != (certificate != nil) {
			return unsuitable("The listener '%s' needs a frontendIPConfiguration, a frontendPort, the protocol Http or Https, and an sslCertificate exactly for Https.", listener["name"])
		}
		place := frontend["id"].(string) + " " + port["id"].(string)
		if before := protocols[place]; before != "" && before != protocol {
			return unsuitable("The listener '%s' uses the frontend and port of a listener with another protocol.", listener["name"])
		}
		protocols[place] = protocol
		hosts := strings_(listener, "properties.hostNames")
		if single := text(listener, "properties.hostName"); single != "" && len(hosts) > 0 || len(hosts) > 5 {
			return unsuitable("The listener '%s' has either a hostName or at most 5 hostNames.", listener["name"])
		} else if single != "" {
			hosts = []string{single}
		}
		for _, host := range hosts {
			if !siteName(host, true) {
				return unsuitable("The host name '%s' of the listener '%s' is not valid.", host, listener["name"])
			}
		}
		if len(hosts) == 0 {
			hosts = []string{""}
		}
		for _, host := range hosts {
			site := place + " " + strings.ToLower(host)
			if sites[site] {
				return unsuitable("The listener '%s' uses the frontend, port and host name of another listener.", listener["name"])
			}
			sites[site] = true
		}
	}
	return nil
}

// destination resolves where a rule or path sends requests: to a pool with
// settings, or to a redirection.
func (p *parts) destination(rule map[string]any, member func(string) string, users string) error {
	pool, err := p.target(rule, member("backendAddressPool"), "backendAddressPools")
	if err != nil {
		return err
	}
	settings, err := p.target(rule, member("backendHttpSettings"), "backendHttpSettingsCollection")
	if err != nil {
		return err
	}
	redirect, err := p.target(rule, member("redirectConfiguration"), "redirectConfigurations")
	if err != nil {
		return err
	}
	if _, err := p.target(rule, member("rewriteRuleSet"), "rewriteRuleSets"); err != nil {
		return err
	}
	if redirect != nil && (pool != nil || settings != nil) || redirect == nil && (pool == nil || settings == nil) {
		return unsuitable("'%s' needs either a backend address pool with backend HTTP settings, or a redirectConfiguration.", rule["name"])
	}
	link(redirect, users, rule)
	return nil
}

func gatewayRules(c *Change, p *parts) error {
	redirects, err := p.add("redirectConfigurations", "requestRoutingRules", "urlPathMaps", "pathRules")
	if err != nil {
		return err
	}
	for _, redirect := range redirects {
		listener, err := p.target(redirect, "targetListener", "httpListeners")
		if err != nil {
			return err
		}
		to := text(redirect, "properties.targetUrl")
		parsed, err := url.Parse(to)
		if (listener == nil) == (to == "") || text(redirect, "properties.redirectType") == "" || to != "" && (err != nil || !equalsAny(parsed.Scheme, "http", "https") || parsed.Host == "") {
			return unsuitable("The redirect configuration '%s' needs a redirectType and either a targetListener or an HTTP or HTTPS targetUrl.", redirect["name"])
		}
	}
	if _, err := p.add("rewriteRuleSets"); err != nil {
		return err
	}
	maps, err := p.add("urlPathMaps")
	if err != nil {
		return err
	}
	for _, m := range maps {
		if err := p.destination(m, func(member string) string { return "default" + strings.ToUpper(member[:1]) + member[1:] }, "urlPathMaps"); err != nil {
			return err
		}
		paths, err := p.below(m, "pathRules", "pathRules")
		if err != nil {
			return err
		}
		if len(paths) == 0 {
			return unsuitable("The URL path map '%s' needs a path rule.", m["name"])
		}
		for _, rule := range paths {
			patterns := strings_(rule, "properties.paths")
			for _, pattern := range patterns {
				if !pathPattern.MatchString(pattern) {
					return unsuitable("The path '%s' of '%s' must start with '/', have a '*' only at the end, and have no '?' or '#'.", pattern, rule["name"])
				}
			}
			if len(patterns) == 0 {
				return unsuitable("The path rule '%s' needs a path.", rule["name"])
			}
			if err := p.destination(rule, func(member string) string { return member }, "pathRules"); err != nil {
				return err
			}
		}
	}
	rules, err := p.add("requestRoutingRules")
	if err != nil {
		return err
	}
	priorities, served := map[int64]bool{}, map[string]bool{}
	for _, rule := range rules {
		priority, ok := number(rule, "properties.priority")
		if !ok || priorities[priority] {
			return unsuitable("The rule '%s' needs a priority that no other rule of the application gateway has.", rule["name"])
		}
		priorities[priority] = true
		listener, err := p.target(rule, "httpListener", "httpListeners")
		if err != nil {
			return err
		}
		if listener == nil || served[listener["id"].(string)] {
			return unsuitable("The rule '%s' needs a httpListener that no other rule of the application gateway has.", rule["name"])
		}
		served[listener["id"].(string)] = true
		paths, err := p.target(rule, "urlPathMap", "urlPathMaps")
		if err != nil {
			return err
		}
		switch text(rule, "properties.ruleType") {
		case "Basic":
			if paths != nil {
				return unsuitable("The rule '%s' of the type Basic cannot have a urlPathMap.", rule["name"])
			}
			if err := p.destination(rule, func(member string) string { return member }, "requestRoutingRules"); err != nil {
				return err
			}
		case "PathBasedRouting":
			if paths == nil {
				return unsuitable("The rule '%s' of the type PathBasedRouting needs a urlPathMap.", rule["name"])
			}
		default:
			return refuse("The ruleType of '%s' must be Basic or PathBasedRouting; advanced routing is not simulated.", rule["name"])
		}
	}
	if len(rules) == 0 {
		return unsuitable("An application gateway needs a request routing rule.")
	}
	return nil
}

func wafPolicyCheck(c *Change) error {
	rules := objects(c.Document, splitRef("properties.customRules[]"))
	if len(rules) > 100 {
		return unsuitable("A Web Application Firewall policy has at most 100 custom rules.")
	}
	names, priorities := map[string]bool{}, map[int64]bool{}
	for _, rule := range rules {
		label := strings.ToLower(text(rule, "name"))
		priority, _ := number(rule, "priority")
		if priority < 1 || priority > 100 || priorities[priority] || names[label] && label != "" {
			return unsuitable("The custom rule '%s' needs a unique priority between 1 and 100, and a unique name.", text(rule, "name"))
		}
		names[label], priorities[priority] = true, true
		if err := wafRule(rule); err != nil {
			return err
		}
	}
	sets := map[string]bool{}
	for _, set := range objects(c.Document, splitRef("properties.managedRules.managedRuleSets[]")) {
		kind := strings.ToLower(text(set, "ruleSetType"))
		if sets[kind] {
			return unsuitable("The managed rule set '%s' is used twice.", text(set, "ruleSetType"))
		}
		sets[kind] = true
	}
	return nil
}

func wafRule(rule map[string]any) error {
	label := text(rule, "name")
	threshold, _ := number(rule, "rateLimitThreshold")
	groups := objects(rule, splitRef("groupByUserSession[]"))
	switch text(rule, "ruleType") {
	case "RateLimitRule":
		if threshold < 1 || text(rule, "rateLimitDuration") == "" || len(groups) == 0 {
			return unsuitable("The rate limit rule '%s' needs a rateLimitThreshold, a rateLimitDuration and groupByUserSession.", label)
		}
	case "MatchRule":
		if present(rule, "rateLimitThreshold") || present(rule, "rateLimitDuration") || len(groups) > 0 {
			return unsuitable("Only a rule of the type RateLimitRule can have a rate limit; '%s' has another type.", label)
		}
	default:
		return unsuitable("The ruleType of '%s' must be MatchRule or RateLimitRule.", label)
	}
	conditions := objects(rule, splitRef("matchConditions[]"))
	if len(conditions) == 0 {
		return unsuitable("The custom rule '%s' needs a match condition.", label)
	}
	for _, condition := range conditions {
		variables, values := objects(condition, splitRef("matchVariables[]")), strings_(condition, "matchValues")
		operator := text(condition, "operator")
		if len(variables) == 0 || (operator == "Any") != (len(values) == 0) {
			return unsuitable("Each match condition of '%s' needs a match variable, and match values unless the operator is Any.", label)
		}
		if operator != "IPMatch" {
			continue
		}
		for _, variable := range variables {
			if text(variable, "variableName") != "RemoteAddr" {
				return unsuitable("The operator IPMatch of '%s' can only be used with the match variable RemoteAddr.", label)
			}
		}
		for _, value := range values {
			if !addressOrPrefix(value) {
				return unsuitable("The match value '%s' of '%s' is not an IP address or range.", value, label)
			}
		}
	}
	return nil
}

func addressOrPrefix(value string) bool {
	if _, err := netip.ParseAddr(value); err == nil {
		return true
	}
	_, err := netip.ParsePrefix(value)
	return err == nil
}
