package catalog

import (
	"maps"
	"testing"
)

func fileCacheInput(extra map[string]any) map[string]any {
	input := map[string]any{"FileCacheType": "LUSTRE", "FileCacheTypeVersion": "2.12", "StorageCapacity": 1200.0, "SubnetIds": []any{"subnet-0a1b2c3d"},
		"LustreConfiguration": map[string]any{"PerUnitStorageThroughput": 1000.0, "DeploymentType": "CACHE_1", "MetadataConfiguration": map[string]any{"StorageCapacity": 2400.0}}}
	maps.Copy(input, extra)
	return input
}

func TestFileCacheStoresItsDataRepositoryAssociations(t *testing.T) {
	h := newHarness(t, fsx)
	associations := func(input map[string]any) []any {
		t.Helper()
		listed := h.json1("fsx", "DescribeDataRepositoryAssociations", input)
		expect(t, listed, 200, "")
		return listed.body["Associations"].([]any)
	}
	input := fileCacheInput(map[string]any{
		"ClientRequestToken": "token-1", "CopyTagsToDataRepositoryAssociations": true, "Tags": []any{map[string]any{"Key": "team", "Value": "a"}},
		"DataRepositoryAssociations": []any{
			map[string]any{"FileCachePath": "/ns1/", "DataRepositoryPath": "s3://bucket-1/data"},
			map[string]any{"FileCachePath": "/ns2", "DataRepositoryPath": "s3://bucket-1/data2/"}}})

	// A cache and its associations are created together or not at all.
	for _, action := range []string{"fsx:CreateDataRepositoryAssociation", "fsx:TagResource"} {
		h.policy.deny[action] = true
		expect(t, h.json1("fsx", "CreateFileCache", input), 403, "AccessDeniedException")
		delete(h.policy.deny, action)
	}
	if caches := h.json1("fsx", "DescribeFileCaches", map[string]any{}); len(caches.body["FileCaches"].([]any)) != 0 || len(associations(map[string]any{})) != 0 {
		t.Fatalf("a denied creation left records: %s", caches.raw)
	}
	created := h.json1("fsx", "CreateFileCache", input)
	expect(t, created, 200, "")
	cache := created.body["FileCache"].(map[string]any)
	id, ids := str(cache["FileCacheId"]), cache["DataRepositoryAssociationIds"].([]any)
	mount := str(cache["LustreConfiguration"].(map[string]any)["MountName"])
	if cache["DNSName"] != id+".fsx.us-east-1.amazonaws.com" || len(mount) != 8 || cache["Lifecycle"] != "CREATING" || len(ids) != 2 {
		t.Fatalf("created cache %s", created.raw)
	}
	replay := h.json1("fsx", "CreateFileCache", input)
	expect(t, replay, 200, "")
	if replay.raw != created.raw || len(associations(map[string]any{})) != 2 {
		t.Fatalf("a replay changed the cache: %s", replay.raw)
	}
	expect(t, h.json1("fsx", "CreateFileCache", fileCacheInput(map[string]any{"ClientRequestToken": "token-1"})), 400, "IncompatibleParameterError")

	filter := func(name string, values ...any) map[string]any {
		return map[string]any{"Filters": []any{map[string]any{"Name": name, "Values": values}}}
	}
	linked := associations(filter("file-cache-id", id))
	first := linked[0].(map[string]any)
	if len(linked) != 2 || first["AssociationId"] != ids[0] || first["FileCacheId"] != id || first["DataRepositoryPath"] != "s3://bucket-1/data/" ||
		first["Lifecycle"] != "CREATING" || len(first["Tags"].([]any)) != 1 ||
		first["ResourceARN"] != "arn:aws:fsx:us-east-1:000000000000:association/"+id+"/"+str(ids[0]) {
		t.Fatalf("associations %v", linked)
	}
	if len(associations(filter("data-repository-type", "NFS"))) != 0 || len(associations(filter("file-system-id", "fs-0123456789abcdef0"))) != 0 {
		t.Fatal("a filter kept an association that does not match")
	}
	expect(t, h.json1("fsx", "DescribeDataRepositoryAssociations", filter("data-repository-type", "SMB")), 400, "InvalidDataRepositoryType")
	expect(t, h.json1("fsx", "DescribeDataRepositoryAssociations", filter("volume-id", "v")), 400, "BadRequest")
	expect(t, h.json1("fsx", "DescribeDataRepositoryAssociations", map[string]any{"AssociationIds": []any{"dra-0123456789abcdef0"}}), 400, "DataRepositoryAssociationNotFound")

	h.policy.deny["fsx:DeleteDataRepositoryAssociation "+str(first["ResourceARN"])] = true
	expect(t, h.json1("fsx", "DeleteFileCache", map[string]any{"FileCacheId": id}), 403, "AccessDeniedException")
	clear(h.policy.deny)
	expect(t, h.json1("fsx", "DeleteFileCache", map[string]any{"FileCacheId": id}), 200, "")
	if left := associations(map[string]any{}); len(left) != 0 {
		t.Fatalf("associations outlived their cache: %v", left)
	}
}

func TestFileCacheRefusesUndocumentedValues(t *testing.T) {
	lustre := func(throughput, metadata int) map[string]any {
		return map[string]any{"LustreConfiguration": map[string]any{"PerUnitStorageThroughput": throughput, "DeploymentType": "CACHE_1",
			"MetadataConfiguration": map[string]any{"StorageCapacity": metadata}}}
	}
	h := newHarness(t, fsx)
	for name, c := range map[string]struct {
		change map[string]any
		code   string
	}{
		"smallest":           {nil, ""},
		"increment":          {map[string]any{"StorageCapacity": 7200}, ""},
		"no storage":         {map[string]any{"StorageCapacity": 0}, "BadRequest"},
		"between increments": {map[string]any{"StorageCapacity": 3600}, "BadRequest"},
		"another version":    {map[string]any{"FileCacheTypeVersion": "2.15"}, "BadRequest"},
		"throughput":         {lustre(125, 2400), "InvalidPerUnitStorageThroughput"},
		"metadata storage":   {lustre(1000, 1200), "BadRequest"},
	} {
		status := 200
		if c.code != "" {
			status = 400
		}
		t.Run(name, func(t *testing.T) {
			expect(t, h.json1("fsx", "CreateFileCache", fileCacheInput(c.change)), status, c.code)
		})
	}
}

func TestFileCacheRefusesUndocumentedAssociations(t *testing.T) {
	link := func(cache, repository string, extra ...any) map[string]any {
		out := map[string]any{"FileCachePath": cache, "DataRepositoryPath": repository}
		if len(extra) > 0 {
			out["DataRepositorySubdirectories"] = extra
		}
		return out
	}
	for name, c := range map[string]struct {
		links []any
		code  string
	}{
		"nfs exports at the root":  {[]any{link("/", "nfs://filer.example.com", "/a", "/ab")}, ""},
		"nfs export":               {[]any{link("/ns1", "nfs://filer.example.com/a"), link("/ns10", "nfs://filer.example.com/b")}, ""},
		"mixed repository types":   {[]any{link("/ns1", "s3://bucket-1"), link("/ns2", "nfs://filer.example.com/a")}, "BadRequest"},
		"overlapping cache paths":  {[]any{link("/ns1", "s3://bucket-1"), link("/ns0", "s3://bucket-3"), link("/ns1/sub", "s3://bucket-2")}, "BadRequest"},
		"overlapping repositories": {[]any{link("/ns1", "s3://bucket-1"), link("/ns2", "s3://bucket-1/data")}, "BadRequest"},
		"s3 at the root":           {[]any{link("/", "s3://bucket-1")}, "BadRequest"},
		"s3 with exports":          {[]any{link("/ns1", "s3://bucket-1", "/a")}, "BadRequest"},
		"nfs without an export":    {[]any{link("/ns1", "nfs://filer.example.com")}, "BadRequest"},
		"another scheme":           {[]any{link("/ns1", "https://example.com/a")}, "BadRequest"},
		"relative cache path":      {[]any{link("ns1", "s3://bucket-1")}, "BadRequest"},
	} {
		err := fsxFileCache(fileCacheInput(map[string]any{"DataRepositoryAssociations": c.links}))
		if f, _ := err.(*fault); c.code == "" && err != nil || c.code != "" && (f == nil || f.code != c.code) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
