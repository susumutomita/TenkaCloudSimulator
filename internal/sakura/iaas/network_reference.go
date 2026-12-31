package iaas

import (
	"fmt"
	"net/http"
	"strings"
)

type schema = map[string]any

func networkFields(properties schema, required ...string) schema {
	out := schema{"type": "object", "properties": properties}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

func networkContent(body schema) schema {
	return schema{"application/json": schema{"schema": body}}
}

// NetworkReference describes the configuration fields used by the local
// console. Names, collections, quotas and valid links come from the IaaS
// handler. The host supplies its own fixed zone, never a client-selected URL.
func NetworkReference(endpoint string) schema {
	text := schema{"type": "string"}
	number := schema{"type": "integer", "minimum": 0}
	id := schema{"type": "string", "pattern": "^[1-9][0-9]{0,18}$"}
	name := schema{"type": "string", "minLength": 1, "maxLength": 64, "example": "lab"}
	description := schema{"type": "string", "maxLength": 512}
	ip := schema{"type": []string{"string", "null"}, "example": "192.0.2.7", "description": "Optional IPv4 note. Use null or an empty string to clear it."}
	hash := schema{"type": "string", "pattern": "^[0-9a-f]{32}$", "description": "Copy ExpressionHash from a fresh GET. A changed rule list returns 409."}
	ok := schema{"type": "boolean", "const": true}
	ack := networkFields(schema{"Success": ok, "is_ok": ok}, "Success", "is_ok")
	ref := networkFields(schema{"ID": id, "Name": text}, "ID")
	nullable := func(s schema) schema { return schema{"oneOf": []schema{s, {"type": "null"}}} }
	rule := networkFields(schema{
		"Protocol":      schema{"type": "string", "enum": []string{"tcp", "udp", "ip", "icmp", "fragment"}},
		"Action":        schema{"type": "string", "enum": []string{"allow", "deny"}},
		"SourceNetwork": schema{"type": "string", "description": "IPv4 address or CIDR, or empty."},
		"SourcePort":    text, "DestinationPort": text, "Description": description,
	}, "Protocol", "Action")
	rules := schema{"type": "array", "maxItems": 30, "items": rule, "example": []any{},
		"description": "Ordered rules, at most 8192 bytes of normalized JSON. Ports are for TCP or UDP only. At most one port may be a range."}
	failure := networkFields(schema{"is_ok": schema{"type": "boolean", "const": false}, "error_code": text, "error_msg": text, "status": text, "serial": text})
	paths := map[string]schema{}
	add := func(k kind, method, path, operation, info string, input, output schema) {
		if paths[path] == nil {
			paths[path] = schema{}
		}
		status := "200"
		if method == http.MethodPost {
			status = "201"
		}
		entry := schema{"operationId": "Sakura" + operation, "summary": operation, "tags": []string{k.many}, "description": info,
			"responses": schema{
				status:    schema{"description": "Local configuration", "content": networkContent(output)},
				"default": schema{"description": "Invalid input (400), local access required (401 or 403), missing resource (404), quota exceeded (406), conflict (409), or unsupported option (501).", "content": networkContent(failure)},
			}}
		var params []schema
		for _, key := range []string{"id", "target"} {
			if strings.Contains(path, "{"+key+"}") {
				params = append(params, schema{"name": key, "in": "path", "required": true, "schema": id})
			}
		}
		if len(params) > 0 {
			entry["parameters"] = params
		}
		if input != nil {
			entry["requestBody"] = schema{"required": true, "content": networkContent(input)}
		}
		paths[path][strings.ToLower(method)] = entry
	}
	for _, key := range []string{"switch", "bridge", "interface", "packetfilter"} {
		k := kinds[key]
		path := "/" + key
		item := path + "/{id}"
		fields := schema{"Name": name, "Description": description}
		row := schema{"ID": id, "Name": text, "Description": text, "CreatedAt": text}
		required := "Name"
		creation := fmt.Sprintf("Up to %d per team.", k.limit)
		change := "Only supplied fields change."
		switch key {
		case "switch":
			row["Bridge"], row["ServerCount"] = nullable(ref), number
		case "bridge":
			row["SwitchInZone"] = nullable(ref)
		case "interface":
			required = "Server"
			creation += fmt.Sprintf(" Use an existing server ID. Up to %d interfaces per server.", maxServerInterfaces)
			fields = schema{"Server": networkFields(schema{"ID": id}, "ID"), "UserIPAddress": ip}
			row = schema{"ID": id, "MACAddress": text, "UserIPAddress": ip, "Server": nullable(ref),
				"Switch":       nullable(networkFields(schema{"ID": id, "Scope": text, "Name": text}, "ID", "Scope")),
				"PacketFilter": nullable(ref), "CreatedAt": text}
		case "packetfilter":
			change += " Supplying Expression replaces all previous rules."
			fields["Expression"] = rules
			row["Expression"], row["ExpressionHash"] = rules, hash
		}
		resource := networkFields(row, "ID")
		result := networkFields(schema{"is_ok": ok, k.one: resource}, "is_ok", k.one)
		page := networkFields(schema{"is_ok": ok, "From": number, "Count": number, "Total": number,
			k.many: schema{"type": "array", "items": resource, "maxItems": k.limit}}, "is_ok", "From", "Count", "Total", k.many)
		add(k, "GET", path, "List"+k.many, "Lists all records. The native API also accepts a JSON search query.", nil, page)
		create := networkFields(schema{k.one: networkFields(fields, required)}, k.one)
		add(k, "POST", path, "Create"+k.one, creation, create, result)
		add(k, "GET", item, "Get"+k.one, "Read the saved configuration.", nil, result)
		if key == "interface" {
			fields = schema{"UserIPAddress": ip}
		}
		update := networkFields(schema{k.one: networkFields(fields)}, k.one)
		if key == "packetfilter" {
			update = networkFields(schema{k.one: networkFields(fields), "OriginalExpressionHash": hash}, k.one, "OriginalExpressionHash")
		}
		add(k, "PUT", item, "Update"+k.one, change, update, result)
		add(k, "DELETE", item, "Delete"+k.one, "Disconnect resources in use before deleting them.", nil, ack)
		for _, to := range k.to {
			dest := kinds[to].one
			link := item + "/to/" + to
			add(k, "PUT", link+"/{target}", "Connect"+k.one+"To"+dest, "Disconnect an existing link of this type first.", nil, ack)
			add(k, "DELETE", link, "Disconnect"+k.one+"From"+dest, "Remove this link without deleting either endpoint.", nil, ack)
			if to == "switch" {
				add(k, "PUT", link+"/shared", "ConnectInterfaceToShared", "Only the first interface of a server can use the shared segment. No global IP address is assigned.", nil, ack)
			}
		}
	}
	return schema{"openapi": "3.1.0", "info": schema{
		"title": "Sakura Cloud networking", "version": "1.1",
		"description": "Configuration only. No packets move and no rules run. Sign in as the configured owner. Send supplies the public Sakura protocol marker. This reference shows the fields and update checks used by the console.",
	}, "servers": []schema{{"url": endpoint}}, "paths": paths}
}
