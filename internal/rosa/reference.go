package rosa

import (
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func Capabilities() map[string]any {
	names := make([]string, 0, len(operations))
	for _, op := range operations {
		names = append(names, op.name)
	}
	return map[string]any{"endpoint": Endpoint, "operations": names, "regions": regions, "console": true,
		"provisioning": false, "bounds": Bounds, "reference": "/_simulator/docs/rosa.html"}
}

type object = map[string]any

func fields(properties object, required ...string) object {
	return object{"type": "object", "additionalProperties": false, "properties": properties, "required": required}
}

func jsonContent(schema object) object {
	return object{"application/json": object{"schema": schema}}
}

func linkSchema(kind string, id object) object {
	return fields(object{"kind": object{"type": "string", "const": kind}, "id": id}, "id")
}

// Reference builds the Scalar document from the operations used by ServeHTTP.
func Reference() object {
	name := object{"type": "string", "pattern": namePattern, "example": "demo"}
	id := object{"type": "string", "pattern": idPattern}
	multi := object{"type": "boolean", "default": false}
	region := object{"type": "string", "enum": regions}
	product := object{"type": "string", "const": "rosa"}
	aws := fields(object{
		"account_id": object{"type": "string", "const": account},
		"sts":        fields(object{"role_arn": object{"type": "string", "pattern": rolePattern, "example": rolePrefix + "demo-installer"}}, "role_arn"),
	}, "account_id", "sts")
	desired := fields(object{"compute": object{"type": "integer", "minimum": 2, "maximum": 12,
		"description": "Desired workers. Use multiples of three for multi-AZ. Defaults to two or three on creation."}}, "compute")
	kind := object{"type": "string", "const": "Cluster"}
	create := fields(object{"kind": kind, "name": name, "product": linkSchema("Product", product), "region": linkSchema("CloudRegion", region),
		"aws": aws, "nodes": desired, "multi_az": multi}, "name", "product", "region", "aws")
	update := fields(object{"kind": kind, "nodes": desired}, "nodes")
	pending := object{"type": "string", "const": "pending"}
	text := object{"type": "string"}
	item := fields(object{"kind": kind, "id": id, "href": text, "name": name, "product": linkSchema("ProductLink", product),
		"region": linkSchema("CloudRegionLink", region), "aws": aws, "nodes": desired, "multi_az": multi, "state": pending,
		"creation_timestamp": object{"type": "string", "format": "date-time"}, "status": fields(object{"state": pending, "description": text}, "state", "description"),
	}, "kind", "id", "name", "state", "region", "nodes")
	num := object{"type": "integer"}
	page := fields(object{"kind": object{"const": "ClusterList"}, "items": object{"type": "array", "items": item},
		"page": num, "size": num, "total": num}, "items", "page", "size", "total")
	failure := fields(object{"kind": object{"const": "Error"}, "status": num, "code": text, "reason": text}, "status", "code", "reason")
	paths := map[string]object{Path: {}, Path + "/{id}": {}}
	for _, op := range operations {
		params := []object{}
		if op.path != Path {
			params = append(params, object{"name": "id", "in": "path", "required": true, "schema": id})
		}
		success := object{"description": "Cluster configuration"}
		responses := object{strconv.Itoa(op.status): success, "default": object{"description": "Local OCM error", "content": jsonContent(failure)}}
		entry := object{"operationId": op.name, "summary": op.name, "responses": responses}
		result := item
		if op.name == "ListClusters" {
			result = page
			params = append(params, object{"name": "page", "in": "query", "schema": object{"type": "integer", "minimum": 1, "maximum": 1000000, "default": 1}},
				object{"name": "size", "in": "query", "schema": object{"type": "integer", "minimum": 1, "maximum": 100, "default": 100}})
		}
		if op.method == "POST" || op.method == "DELETE" {
			params = append(params, object{"name": "dry_run", "in": "query", "description": "Validate without saving changes. The CLI spelling dryRun is also accepted.", "schema": object{"type": "boolean", "default": false}})
			responses["204"] = object{"description": "Valid preview or successful deletion. No content."}
		}
		if op.method == "POST" || op.method == "PATCH" {
			schema := update
			if op.method == "POST" {
				schema = create
			}
			entry["requestBody"] = object{"required": true, "content": jsonContent(schema)}
		}
		if op.status != 204 {
			success["content"] = jsonContent(result)
		}
		entry["parameters"] = params
		paths[op.path][strings.ToLower(op.method)] = entry
	}
	return object{"openapi": "3.1.0", "info": object{"title": "Red Hat OpenShift Service on AWS", "version": "v1", "description": Bounds + " Use the local owner session."},
		"servers": []object{{"url": provider.Prefix + Name}}, "paths": paths}
}
