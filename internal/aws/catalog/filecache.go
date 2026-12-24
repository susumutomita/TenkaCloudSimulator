package catalog

import (
	"crypto/sha256"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Amazon File Cache (the FSx API). Caches and their data repository
// associations are records: nothing reads the linked repository or listens at
// the mount address, so both stay CREATING.

// fsxRepositoryPath splits a data repository path into its host and path.
var fsxRepositoryPath = regexp.MustCompile(`^(s3://[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]|nfs://[^/\s]+)(/.*)?$`)

// fsxFileCache applies the values the CreateFileCache reference documents; the
// model alone accepts wider ranges.
func fsxFileCache(input map[string]any) error {
	lustre, ok := input["LustreConfiguration"].(map[string]any)
	if !ok {
		return Failure("MissingFileCacheConfiguration", "LustreConfiguration is required for a LUSTRE cache.")
	}
	metadata, _ := lustre["MetadataConfiguration"].(map[string]any)
	storage, _ := Number(input["StorageCapacity"])
	throughput, _ := Number(lustre["PerUnitStorageThroughput"])
	mdt, _ := Number(metadata["StorageCapacity"])
	switch {
	case input["FileCacheTypeVersion"] != "2.12":
		return Failure("BadRequest", "FileCacheTypeVersion must be 2.12.")
	case storage != 1200 && (storage <= 0 || int64(storage)%2400 != 0):
		return Failure("BadRequest", "StorageCapacity must be 1200, 2400 or a multiple of 2400 GiB.")
	case throughput != 1000:
		return Failure("InvalidPerUnitStorageThroughput", "PerUnitStorageThroughput must be 1000.")
	case mdt != 2400:
		return Failure("BadRequest", "MetadataConfiguration.StorageCapacity must be 2400 GiB.")
	}
	if err := fsxAssociations(input); err != nil {
		return err
	}
	return fsxNetwork(input)
}

// fsxAssociations applies the documented rules for the data repository
// associations of one cache, and ends S3 paths with "/" as the service does.
func fsxAssociations(input map[string]any) error {
	links, _ := input["DataRepositoryAssociations"].([]any)
	var kinds, caches, repositories []string
	for _, item := range links {
		link := item.(map[string]any)
		cache, _ := link["FileCachePath"].(string)
		repository, _ := link["DataRepositoryPath"].(string)
		exports, subdirectories := link["DataRepositorySubdirectories"].([]any)
		nfs, configured := link["NFS"].(map[string]any)
		servers, _ := nfs["DnsIps"].([]any)
		parts := fsxRepositoryPath.FindStringSubmatch(repository)
		if parts == nil {
			return Failure("BadRequest", "DataRepositoryPath must be s3://bucket/prefix/, nfs://domain/export, or nfs://domain with DataRepositorySubdirectories.")
		}
		host, path := parts[1], strings.TrimRight(parts[2], "/")
		kind := fsxRepositoryType(repository)
		kinds = append(kinds, kind)
		switch {
		case kind != kinds[0]:
			return Failure("BadRequest", "All data repository associations of a cache must link to the same type of repository, either S3 or NFS.")
		case kind == "S3" && (subdirectories || configured):
			return Failure("BadRequest", "NFS and DataRepositorySubdirectories do not apply to an S3 data repository.")
		case kind == "NFS" && (path == "") != (len(exports) > 0):
			return Failure("BadRequest", "Name an NFS export in DataRepositoryPath, or name only the domain there and the exports in DataRepositorySubdirectories.")
		case len(servers) > 2:
			return Failure("BadRequest", "At most 2 DnsIps are supported.")
		case !strings.HasPrefix(cache, "/"):
			return Failure("BadRequest", "FileCachePath must start with a forward slash.")
		case strings.Trim(cache, "/") == "" && len(exports) == 0:
			return Failure("BadRequest", "FileCachePath can be / only for an NFS association with DataRepositorySubdirectories.")
		}
		if kind == "S3" {
			link["DataRepositoryPath"] = host + path + "/"
		}
		caches = append(caches, strings.TrimRight(cache, "/")+"/")
		if len(exports) == 0 {
			repositories = append(repositories, host+path+"/")
		}
		for _, item := range exports {
			export, _ := item.(string)
			if !strings.HasPrefix(export, "/") {
				return Failure("BadRequest", "Each entry of DataRepositorySubdirectories must start with a forward slash.")
			}
			repositories = append(repositories, host+strings.TrimRight(export, "/")+"/")
		}
	}
	if fsxOverlap(caches) || fsxOverlap(repositories) {
		return Failure("BadRequest", "Data repository associations cannot have overlapping cache paths or overlapping data repository paths.")
	}
	return nil
}

// fsxOverlap reports whether a path, each ending with "/", contains another.
// Once sorted, a path that contains others stands directly before one of them.
func fsxOverlap(paths []string) bool {
	slices.Sort(paths)
	for i := 1; i < len(paths); i++ {
		if strings.HasPrefix(paths[i], paths[i-1]) {
			return true
		}
	}
	return false
}

func fsxRepositoryType(path any) string {
	if text, _ := path.(string); strings.HasPrefix(text, "s3://") {
		return "S3"
	}
	return "NFS"
}

// fsxFilters maps each filter name an operation documents to the stored member
// it compares, as a dotted path.
type fsxFilters map[string]string

// fsxAssociationFilters are the filters of DescribeDataRepositoryAssociations.
var fsxAssociationFilters = fsxFilters{"file-cache-id": "FileCacheId", "file-system-id": "FileSystemId", "data-repository-type": "DataRepositoryPath"}

// check refuses the filters the operation does not document.
func (f fsxFilters) check(input map[string]any) error {
	filters, _ := input["Filters"].([]any)
	for _, item := range filters {
		filter := item.(map[string]any)
		name, _ := filter["Name"].(string)
		values, _ := filter["Values"].([]any)
		switch {
		case f[name] == "":
			return Failure("BadRequest", "Supported filters are "+strings.Join(slices.Sorted(maps.Keys(f)), ", ")+".")
		case len(values) == 0:
			return Failure("BadRequest", "A filter needs a name and at least one value.")
		case name == "data-repository-type" && slices.ContainsFunc(values, func(value any) bool { return value != "S3" && value != "NFS" }):
			return Failure("InvalidDataRepositoryType", "data-repository-type is S3 or NFS.")
		}
	}
	return nil
}

// keep applies every filter; one of its values must match.
func (f fsxFilters) keep(input, document map[string]any) bool {
	filters, _ := input["Filters"].([]any)
	for _, item := range filters {
		filter := item.(map[string]any)
		name := filter["Name"].(string)
		actual := lookupPath(document, f[name])
		if name == "data-repository-type" {
			actual = fsxRepositoryType(actual)
		}
		if !slices.Contains(filter["Values"].([]any), actual) {
			return false
		}
	}
	return true
}

// fsxMountAddress derives the DNS name and the mount name of a cache from its
// identity, so a cache stored before they were reported has them too.
func fsxMountAddress(document map[string]any) {
	id, _ := document["FileCacheId"].(string)
	arn, _ := document["ResourceARN"].(string)
	parts := strings.Split(arn, ":")
	lustre, ok := document["LustreConfiguration"].(map[string]any)
	if !ok || len(parts) < 4 {
		return
	}
	document["DNSName"] = id + ".fsx." + parts[3] + ".amazonaws.com"
	digest := sha256.Sum256([]byte(id))
	name := digest[:8]
	for i := range name {
		name[i] = 'a' + name[i]%26
	}
	lustre = maps.Clone(lustre)
	lustre["MountName"] = string(name)
	document["LustreConfiguration"] = lustre
}
