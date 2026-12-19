package catalog

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// AWS CodeArtifact generic packages. Package, version and asset rows live in
// SQLite beside the repository's catalog row and are removed with it. Only the
// generic format can be published, so only generic packages exist. Nothing
// here is fetched from, or served to, a package manager: the asset bytes
// leave only through GetPackageVersionAsset.

// Simulator limits. None of them is an AWS quota (AWS allows 5 GB per asset
// and 350 assets per package version).
const (
	caMiB                = 1 << 20
	caAssetBytes         = 4 * caMiB
	caVersionAssets      = 20
	caPackageVersions    = 50
	caRepositoryPackages = 50
	caRegionBytes        = 32 * caMiB
	caDefaultPage        = 100
)

const caSchema = `
CREATE TABLE IF NOT EXISTS aws_codeartifact_packages(
 id INTEGER PRIMARY KEY, repository TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 region TEXT NOT NULL, domain TEXT NOT NULL, format TEXT NOT NULL CHECK(format='generic'),
 namespace TEXT NOT NULL CHECK(namespace<>''), name TEXT NOT NULL, UNIQUE(repository, format, namespace, name));
CREATE TABLE IF NOT EXISTS aws_codeartifact_versions(
 id INTEGER PRIMARY KEY, package INTEGER NOT NULL REFERENCES aws_codeartifact_packages(id) ON DELETE CASCADE,
 version TEXT NOT NULL, revision TEXT NOT NULL, published_ms INTEGER NOT NULL,
 status TEXT NOT NULL CHECK(status IN('Published','Unfinished','Unlisted','Archived','Disposed')), UNIQUE(package, version));
CREATE TABLE IF NOT EXISTS aws_codeartifact_assets(
 id INTEGER PRIMARY KEY, version INTEGER NOT NULL REFERENCES aws_codeartifact_versions(id) ON DELETE CASCADE,
 region TEXT NOT NULL, name TEXT NOT NULL, size INTEGER NOT NULL CHECK(size = length(body)),
 md5 TEXT NOT NULL, sha1 TEXT NOT NULL, sha256 TEXT NOT NULL, sha512 TEXT NOT NULL, body BLOB NOT NULL, UNIQUE(version, name));
`

// caKey identifies one generic package inside one repository.
type caKey struct{ domain, repository, format, namespace, name string }

func (q *request) caKey() caKey {
	return caKey{dataText(q.input["domain"]), dataText(q.input["repository"]), dataText(q.input["format"]),
		dataText(q.input["namespace"]), dataText(q.input["package"])}
}

func (q *request) caRepositoryARN(k caKey) string {
	return fmt.Sprintf("arn:aws:codeartifact:%s:%s:repository/%s/%s", q.region, q.e.cfg.Account, k.domain, k.repository)
}

func (q *request) caPackageARN(k caKey) string {
	return fmt.Sprintf("arn:aws:codeartifact:%s:%s:package/%s/%s/%s/%s/%s", q.region, q.e.cfg.Account, k.domain, k.repository, k.format, k.namespace, k.name)
}

// caNamespace is the input check shared by the package operations: the
// namespace is required for generic packages, whose ARN contains it.
func caNamespace(input map[string]any) error {
	if dataText(input["namespace"]) == "" {
		return Failure("ValidationException", "The namespace is required for generic packages.")
	}
	return nil
}

// caNoOriginFilter refuses the package origin restriction filters: no package
// has an origin configuration here, so a filter would be ignored.
func caNoOriginFilter(input map[string]any) error {
	for _, member := range []string{"publish", "upstream"} {
		if _, sent := input[member]; sent {
			return Failure("ValidationException", "The "+member+" package origin filter is not supported: package origin configurations are not stored.")
		}
	}
	return nil
}

func caListVersionsCheck(input map[string]any) error {
	if err := caNamespace(input); err != nil {
		return err
	}
	if status := dataText(input["status"]); status == "Deleted" {
		return Failure("ValidationException", "Deleted package versions are removed and cannot be listed.")
	}
	return nil
}

func caPublishCheck(input map[string]any) error {
	if err := caNamespace(input); err != nil {
		return err
	}
	if dataText(input["format"]) != "generic" {
		return Failure("ValidationException", "Only generic packages can be published.")
	}
	return nil
}

// caStatusSet checks the input shared by the three batch operations. The
// expectedStatus values come from the API reference of each operation. That
// UpdatePackageVersionsStatus refuses expectedStatus Disposed, which its reference
// does not list, is a simulator choice and is unverified. versionRevisions must
// name only versions that the request lists.
func caStatusSet(operation string) func(map[string]any) error {
	return func(input map[string]any) error {
		if err := caNamespace(input); err != nil {
			return err
		}
		if value, sent := input["expectedStatus"].(string); sent && !caIn(value, caExpected[operation]) {
			return Failure("ValidationException", "expectedStatus is not valid for this operation.")
		}
		if value, sent := input["targetStatus"].(string); sent && !caIn(value, []string{"Archived", "Published", "Unlisted"}) {
			return Failure("ValidationException", "targetStatus must be Archived, Published or Unlisted.")
		}
		listed, _ := input["versions"].([]any)
		revisions, _ := input["versionRevisions"].(map[string]any)
		for name := range revisions {
			if !slices.ContainsFunc(listed, func(v any) bool { return dataText(v) == name }) {
				return Failure("ValidationException", "versionRevisions names a version that versions does not list: "+name)
			}
		}
		return nil
	}
}

// caExpected holds the expectedStatus values each operation documents.
var caExpected = map[string][]string{
	"update": {"Archived", "Published", "Unlisted", "Unfinished"},
	"delete": {"Archived", "Disposed", "Published", "Unfinished", "Unlisted"},
}

func caIn(value string, set []string) bool {
	for _, item := range set {
		if item == value {
			return true
		}
	}
	return false
}

func caRepository(db querier, arn string) error {
	if _, err := findARN(db, "codeartifact", arn); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &fault{kind: "notfound", message: "The repository does not exist."}
		}
		return err
	}
	return nil
}

func caNotFound(what string) error {
	return &fault{kind: "notfound", message: "The " + what + " does not exist."}
}

func caMissing(err error) bool {
	var f *fault
	return errors.As(err, &f) && f.kind == "notfound"
}

func caConflict(message string) error {
	return &fault{kind: "conflict", code: "ConflictException", message: message}
}

func caNewRevision() string {
	raw := make([]byte, 16)
	rand.Read(raw) // crypto/rand.Read always fills the buffer and never fails.
	return hex.EncodeToString(raw)
}

// caPackageID returns the stored package, or a not-found fault.
func caPackageID(db querier, repository string, k caKey) (int64, error) {
	var id int64
	err := db.QueryRow("SELECT id FROM aws_codeartifact_packages WHERE repository=? AND format=? AND namespace=? AND name=?",
		repository, k.format, k.namespace, k.name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, caNotFound("package")
	}
	return id, err
}

type caVersion struct {
	id        int64
	version   string
	revision  string
	status    string
	published int64
}

func caScanVersion(s scanner) (caVersion, error) {
	var v caVersion
	err := s.Scan(&v.id, &v.version, &v.revision, &v.status, &v.published)
	return v, err
}

const caVersionColumns = "id, version, revision, status, published_ms"

func caFindVersion(db querier, pkg int64, version string) (caVersion, error) {
	v, err := caScanVersion(db.QueryRow("SELECT "+caVersionColumns+" FROM aws_codeartifact_versions WHERE package=? AND version=?", pkg, version))
	if errors.Is(err, sql.ErrNoRows) {
		return v, caNotFound("package version")
	}
	return v, err
}

func caOrigin(k caKey) map[string]any {
	return map[string]any{"originType": "INTERNAL", "domainEntryPoint": map[string]any{"repositoryName": k.repository}}
}

func caHashes(body []byte) (string, string, string, string) {
	a, b, c, d := md5.Sum(body), sha1.Sum(body), sha256.Sum256(body), sha512.Sum512(body)
	return hex.EncodeToString(a[:]), hex.EncodeToString(b[:]), hex.EncodeToString(c[:]), hex.EncodeToString(d[:])
}

func caAssetSummary(name string, size int64, md5sum, sha1sum, sha256sum, sha512sum string) map[string]any {
	return map[string]any{"name": name, "size": size, "hashes": map[string]any{
		"MD5": md5sum, "SHA-1": sha1sum, "SHA-256": sha256sum, "SHA-512": sha512sum}}
}

// caRoom refuses bytes that would exceed the Region's asset total.
func caRoom(tx *sql.Tx, region string, more int) error {
	var used int64
	if err := tx.QueryRow("SELECT coalesce(sum(size),0) FROM aws_codeartifact_assets WHERE region=?", region).Scan(&used); err != nil {
		return err
	}
	if used+int64(more) > caRegionBytes {
		return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: "The simulator stores at most 32 MiB of package assets per Region."}
	}
	return nil
}

func caQuota(message string) error {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: message}
}

func caPublishVersion(q *request) (map[string]any, error) {
	k := q.caKey()
	if err := q.authorize(q.caPackageARN(k)); err != nil {
		return nil, err
	}
	body, _ := q.input["assetContent"].([]byte)
	name, sent := dataText(q.input["assetName"]), dataText(q.input["assetSHA256"])
	md5sum, sha1sum, sha256sum, sha512sum := caHashes(body)
	if sent != sha256sum {
		return nil, Failure("ValidationException", "assetSHA256 is not the SHA-256 hash of assetContent.")
	}
	unfinished, _ := q.input["unfinished"].(bool)
	version, repository := dataText(q.input["packageVersion"]), q.caRepositoryARN(k)
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		if err := caRepository(tx, repository); err != nil {
			return err
		}
		pkg, err := caPackageID(tx, repository, k)
		missingPackage := caMissing(err)
		if err != nil && !missingPackage {
			return err
		}
		var current caVersion
		exists := false
		if !missingPackage {
			current, err = caFindVersion(tx, pkg, version)
			exists = err == nil
			if err != nil && !caMissing(err) {
				return err
			}
		}
		changed := false
		if exists {
			if current.status == "Disposed" {
				return caConflict("The package version is disposed and its assets are deleted.")
			}
			var storedHash string
			err := tx.QueryRow("SELECT sha256 FROM aws_codeartifact_assets WHERE version=? AND name=?", current.id, name).Scan(&storedHash)
			switch {
			case err == nil && storedHash != sha256sum:
				return caConflict("An asset with this name and different content already exists in the package version.")
			case err == nil:
				// Republishing identical content is idempotent.
			case !errors.Is(err, sql.ErrNoRows):
				return err
			default:
				if current.status != "Unfinished" {
					return caConflict("Assets can only be added to a package version that is Unfinished.")
				}
				if err := caAddAsset(tx, q.region, current.id, name, body, md5sum, sha1sum, sha256sum, sha512sum); err != nil {
					return err
				}
				changed = true
			}
			// The revision names the set of assets, so only a new asset changes it.
			if changed {
				current.revision = caNewRevision()
			}
			if current.status == "Unfinished" && !unfinished {
				current.status, changed = "Published", true
			}
			if changed {
				if _, err := tx.Exec("UPDATE aws_codeartifact_versions SET status=?, revision=? WHERE id=?", current.status, current.revision, current.id); err != nil {
					return err
				}
			}
		} else {
			if missingPackage {
				var count int
				if err := tx.QueryRow("SELECT count(*) FROM aws_codeartifact_packages WHERE repository=?", repository).Scan(&count); err != nil {
					return err
				}
				if count >= caRepositoryPackages {
					return caQuota("The simulator stores at most 50 packages per repository.")
				}
				if pkg, err = nextSeq(tx); err != nil {
					return err
				}
				if _, err := tx.Exec("INSERT INTO aws_codeartifact_packages(id, repository, region, domain, format, namespace, name) VALUES(?,?,?,?,?,?,?)",
					pkg, repository, q.region, k.domain, k.format, k.namespace, k.name); err != nil {
					return err
				}
			} else {
				var count int
				if err := tx.QueryRow("SELECT count(*) FROM aws_codeartifact_versions WHERE package=?", pkg).Scan(&count); err != nil {
					return err
				}
				if count >= caPackageVersions {
					return caQuota("The simulator stores at most 50 versions per package.")
				}
			}
			id, err := nextSeq(tx)
			if err != nil {
				return err
			}
			current = caVersion{id: id, version: version, revision: caNewRevision(), status: "Published", published: q.now().UnixMilli()}
			if unfinished {
				current.status = "Unfinished"
			}
			if _, err := tx.Exec("INSERT INTO aws_codeartifact_versions(id, package, version, revision, published_ms, status) VALUES(?,?,?,?,?,?)",
				id, pkg, version, current.revision, current.published, current.status); err != nil {
				return err
			}
			if err := caAddAsset(tx, q.region, id, name, body, md5sum, sha1sum, sha256sum, sha512sum); err != nil {
				return err
			}
		}
		out = map[string]any{"format": k.format, "namespace": k.namespace, "package": k.name, "version": version,
			"versionRevision": current.revision, "status": current.status,
			"asset": caAssetSummary(name, int64(len(body)), md5sum, sha1sum, sha256sum, sha512sum)}
		return nil
	})
	return out, err
}

func caAddAsset(tx *sql.Tx, region string, version int64, name string, body []byte, md5sum, sha1sum, sha256sum, sha512sum string) error {
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM aws_codeartifact_assets WHERE version=?", version).Scan(&count); err != nil {
		return err
	}
	if count >= caVersionAssets {
		return caQuota("The simulator stores at most 20 assets per package version.")
	}
	if err := caRoom(tx, region, len(body)); err != nil {
		return err
	}
	id, err := nextSeq(tx)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO aws_codeartifact_assets(id, version, region, name, size, md5, sha1, sha256, sha512, body) VALUES(?,?,?,?,?,?,?,?,?,?)",
		id, version, region, name, len(body), md5sum, sha1sum, sha256sum, sha512sum, body)
	return err
}

// caVersionOf authorizes the package, then resolves its repository, package and
// version in db.
func (q *request) caVersionOf(db querier, k caKey, version string) (caVersion, int64, error) {
	if err := caRepository(db, q.caRepositoryARN(k)); err != nil {
		return caVersion{}, 0, err
	}
	pkg, err := caPackageID(db, q.caRepositoryARN(k), k)
	if err != nil {
		return caVersion{}, 0, err
	}
	v, err := caFindVersion(db, pkg, version)
	return v, pkg, err
}

func caGetAsset(q *request) (map[string]any, error) {
	k := q.caKey()
	if err := q.authorize(q.caPackageARN(k)); err != nil {
		return nil, err
	}
	// The status and the bytes are read in one transaction, so a concurrent
	// dispose cannot pair the status of one state with the bytes of another.
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	v, _, err := q.caVersionOf(tx, k, dataText(q.input["packageVersion"]))
	if err != nil {
		return nil, err
	}
	if revision := dataText(q.input["packageVersionRevision"]); revision != "" && revision != v.revision {
		return nil, caNotFound("package version revision")
	}
	switch v.status {
	case "Archived":
		return nil, caConflict("The assets of an Archived package version cannot be downloaded.")
	case "Unfinished":
		return nil, caConflict("The assets of an Unfinished package version cannot be downloaded in the simulator.")
	case "Disposed":
		return nil, caNotFound("asset: the assets of a Disposed package version are deleted")
	}
	name := dataText(q.input["asset"])
	var body []byte
	err = tx.QueryRow("SELECT body FROM aws_codeartifact_assets WHERE version=? AND name=?", v.id, name).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, caNotFound("asset")
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"asset": body, "assetName": name, "packageVersion": v.version, "packageVersionRevision": v.revision}, nil
}

// caPage reads maxResults and nextToken. The default page size of 100 is
// a simulator choice: the documentation states none.
func (q *request) caPage(scope string, descending bool) (int, int64, error) {
	limit := caDefaultPage
	if n, sent := q.input["maxResults"].(int64); sent {
		limit = int(n)
	}
	after := int64(0)
	if descending {
		after = math.MaxInt64
	}
	if token, sent := q.input["nextToken"].(string); sent {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, scope); !ok {
			return 0, 0, &fault{kind: "token", message: "The nextToken does not belong to this " + q.op.Name + " request."}
		}
	}
	return limit, after, nil
}

func caListPackages(q *request) (map[string]any, error) {
	k := q.caKey()
	repository := q.caRepositoryARN(k)
	if err := q.authorize(repository); err != nil {
		return nil, err
	}
	scope := fingerprint(map[string]any{"r": repository, "f": q.input["format"], "n": q.input["namespace"], "p": q.input["packagePrefix"]})
	limit, after, err := q.caPage(scope, false)
	if err != nil {
		return nil, err
	}
	if err := caRepository(q.e.store.db, repository); err != nil {
		return nil, err
	}
	// Prefix filters compare literally: LIKE is not used so % and _ stay data.
	rows, err := q.e.store.db.Query(`SELECT id, format, namespace, name FROM aws_codeartifact_packages
 WHERE repository=? AND id>? AND (?='' OR format=?) AND substr(namespace,1,length(?))=? AND substr(name,1,length(?))=? ORDER BY id`,
		repository, after, k.format, k.format, dataText(q.input["namespace"]), dataText(q.input["namespace"]),
		dataText(q.input["packagePrefix"]), dataText(q.input["packagePrefix"]))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	packages, out := []any{}, map[string]any{}
	for rows.Next() {
		var id int64
		var format, namespace, name string
		if err := rows.Scan(&id, &format, &namespace, &name); err != nil {
			return nil, err
		}
		if len(packages) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, after)
			break
		}
		packages, after = append(packages, map[string]any{"format": format, "namespace": namespace, "package": name}), id
	}
	out["packages"] = packages
	return out, rows.Err()
}

func caDescribePackage(q *request) (map[string]any, error) {
	k := q.caKey()
	if err := q.authorize(q.caPackageARN(k)); err != nil {
		return nil, err
	}
	if err := caRepository(q.e.store.db, q.caRepositoryARN(k)); err != nil {
		return nil, err
	}
	if _, err := caPackageID(q.e.store.db, q.caRepositoryARN(k), k); err != nil {
		return nil, err
	}
	return map[string]any{"package": map[string]any{"format": k.format, "namespace": k.namespace, "name": k.name}}, nil
}

func caListVersions(q *request) (map[string]any, error) {
	k := q.caKey()
	if err := q.authorize(q.caPackageARN(k)); err != nil {
		return nil, err
	}
	scope := fingerprint(map[string]any{"p": q.caPackageARN(k), "s": q.input["status"], "o": q.input["originType"]})
	limit, after, err := q.caPage(scope, true)
	if err != nil {
		return nil, err
	}
	if err := caRepository(q.e.store.db, q.caRepositoryARN(k)); err != nil {
		return nil, err
	}
	pkg, err := caPackageID(q.e.store.db, q.caRepositoryARN(k), k)
	if err != nil {
		return nil, err
	}
	status, origin := dataText(q.input["status"]), dataText(q.input["originType"])
	rows, err := q.e.store.db.Query("SELECT "+caVersionColumns+" FROM aws_codeartifact_versions WHERE package=? AND id<? AND (?='' OR status=?) ORDER BY id DESC",
		pkg, after, status, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions, out := []any{}, map[string]any{}
	for rows.Next() {
		v, err := caScanVersion(rows)
		if err != nil {
			return nil, err
		}
		// Every version was published here, so only INTERNAL origins match.
		if origin != "" && origin != "INTERNAL" {
			continue
		}
		if len(versions) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, after)
			break
		}
		versions, after = append(versions, map[string]any{"version": v.version, "revision": v.revision, "status": v.status, "origin": caOrigin(k)}), v.id
	}
	out["format"], out["namespace"], out["package"], out["versions"] = k.format, k.namespace, k.name, versions
	return out, rows.Err()
}

func caDescribeVersion(q *request) (map[string]any, error) {
	k := q.caKey()
	if err := q.authorize(q.caPackageARN(k)); err != nil {
		return nil, err
	}
	v, _, err := q.caVersionOf(q.e.store.db, k, dataText(q.input["packageVersion"]))
	if err != nil {
		return nil, err
	}
	// The published time is projected through the official shape, which writes
	// the epoch seconds of a rest-json timestamp.
	description := map[string]any{"format": k.format, "namespace": k.namespace, "packageName": k.name,
		"version": v.version, "publishedTime": time.UnixMilli(v.published).UTC(), "revision": v.revision, "status": v.status,
		"origin": caOrigin(k)}
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.b.model.shape(q.official.Output).Members["packageVersion"].Shape, description, 0)
	return map[string]any{"packageVersion": projected}, nil
}

func caListAssets(q *request) (map[string]any, error) {
	k := q.caKey()
	if err := q.authorize(q.caPackageARN(k)); err != nil {
		return nil, err
	}
	scope := fingerprint(map[string]any{"p": q.caPackageARN(k), "v": q.input["packageVersion"]})
	limit, after, err := q.caPage(scope, false)
	if err != nil {
		return nil, err
	}
	v, _, err := q.caVersionOf(q.e.store.db, k, dataText(q.input["packageVersion"]))
	if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.Query("SELECT id, name, size, md5, sha1, sha256, sha512 FROM aws_codeartifact_assets WHERE version=? AND id>? ORDER BY id", v.id, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	assets, out := []any{}, map[string]any{}
	for rows.Next() {
		var id, size int64
		var name, a, b, c, d string
		if err := rows.Scan(&id, &name, &size, &a, &b, &c, &d); err != nil {
			return nil, err
		}
		if len(assets) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, after)
			break
		}
		assets, after = append(assets, caAssetSummary(name, size, a, b, c, d)), id
	}
	out["format"], out["namespace"], out["package"], out["version"], out["versionRevision"], out["assets"] = k.format, k.namespace, k.name, v.version, v.revision, assets
	return out, rows.Err()
}

// caVersionError is one entry of failedVersions.
func caVersionError(code, message string) map[string]any {
	return map[string]any{"errorCode": code, "errorMessage": message}
}

// caChangeVersions runs UpdatePackageVersionsStatus, DeletePackageVersions and
// DisposePackageVersions in one transaction. decide returns the failure of a
// version, or nil and the new status ("" deletes the version). The user guide
// documents the batch as all or nothing: when any version cannot change, no
// version changes and the others are reported as SKIPPED.
func caChangeVersions(q *request, decide func(v caVersion) (map[string]any, string)) (map[string]any, error) {
	k := q.caKey()
	if err := q.authorize(q.caPackageARN(k)); err != nil {
		return nil, err
	}
	revisions, _ := q.input["versionRevisions"].(map[string]any)
	expected := dataText(q.input["expectedStatus"])
	list, _ := q.input["versions"].([]any)
	succeeded, failed := map[string]any{}, map[string]any{}
	err := q.commit(func(tx *sql.Tx) error {
		repository := q.caRepositoryARN(k)
		if err := caRepository(tx, repository); err != nil {
			return err
		}
		pkg, err := caPackageID(tx, repository, k)
		if err != nil {
			return err
		}
		type change struct {
			v      caVersion
			status string
		}
		plan, order := map[string]change{}, []string{}
		for _, item := range list {
			name := dataText(item)
			if _, seen := plan[name]; seen {
				continue
			}
			v, err := caFindVersion(tx, pkg, name)
			switch {
			case caMissing(err):
				failed[name] = caVersionError("NOT_FOUND", "The package version does not exist.")
				continue
			case err != nil:
				return err
			}
			if want, sent := revisions[name]; sent && dataText(want) != v.revision {
				failed[name] = caVersionError("MISMATCHED_REVISION", "The package version revision does not match.")
				continue
			}
			if expected != "" && expected != v.status {
				failed[name] = caVersionError("MISMATCHED_STATUS", "The package version status is "+v.status+", not "+expected+".")
				continue
			}
			failure, status := decide(v)
			if failure != nil {
				failed[name] = failure
				continue
			}
			plan[name] = change{v, status}
			order = append(order, name)
		}
		if len(failed) > 0 {
			for _, name := range order {
				failed[name] = caVersionError("SKIPPED", "Skipped because another package version in the request could not be changed.")
			}
			return nil
		}
		for _, name := range order {
			c := plan[name]
			revision := c.v.revision
			switch c.status {
			case "":
				_, err = tx.Exec("DELETE FROM aws_codeartifact_versions WHERE id=?", c.v.id)
				c.status = "Deleted"
			case c.v.status:
			case "Disposed":
				// The revision names the set of assets, which dispose empties.
				revision = caNewRevision()
				if _, err = tx.Exec("DELETE FROM aws_codeartifact_assets WHERE version=?", c.v.id); err != nil {
					return err
				}
				_, err = tx.Exec("UPDATE aws_codeartifact_versions SET status=?, revision=? WHERE id=?", c.status, revision, c.v.id)
			default:
				_, err = tx.Exec("UPDATE aws_codeartifact_versions SET status=? WHERE id=?", c.status, c.v.id)
			}
			if err != nil {
				return err
			}
			succeeded[name] = map[string]any{"revision": revision, "status": c.status}
		}
		// A package without versions no longer exists.
		_, err = tx.Exec("DELETE FROM aws_codeartifact_packages WHERE id=? AND NOT EXISTS(SELECT 1 FROM aws_codeartifact_versions WHERE package=?)", pkg, pkg)
		return err
	})
	return map[string]any{"successfulVersions": succeeded, "failedVersions": failed}, err
}

func caUpdateStatus(q *request) (map[string]any, error) {
	target := dataText(q.input["targetStatus"])
	return caChangeVersions(q, func(v caVersion) (map[string]any, string) {
		switch {
		case v.status == "Disposed":
			return caVersionError("NOT_ALLOWED", "A Disposed package version cannot change status."), ""
		case v.status == "Unfinished" && target != "Published":
			return caVersionError("NOT_ALLOWED", "An Unfinished package version can only become Published."), ""
		}
		return nil, target
	})
}

func caDeleteVersions(q *request) (map[string]any, error) {
	return caChangeVersions(q, func(caVersion) (map[string]any, string) { return nil, "" })
}

func caDisposeVersions(q *request) (map[string]any, error) {
	return caChangeVersions(q, func(v caVersion) (map[string]any, string) {
		if v.status == "Disposed" {
			return caVersionError("NOT_ALLOWED", "The package version is already Disposed."), ""
		}
		return nil, "Disposed"
	})
}

func caDeletePackage(q *request) (map[string]any, error) {
	k := q.caKey()
	if err := q.authorize(q.caPackageARN(k)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if err := caRepository(tx, q.caRepositoryARN(k)); err != nil {
			return err
		}
		pkg, err := caPackageID(tx, q.caRepositoryARN(k), k)
		if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_codeartifact_packages WHERE id=?", pkg))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"deletedPackage": map[string]any{"format": k.format, "namespace": k.namespace, "package": k.name}}, nil
}

// caDescribeDomain reads the stored domain and reports the repository count
// and asset total from the rows, which the stored description cannot track
// because deleting a repository removes its packages.
func caDescribeDomain(q *request) (map[string]any, error) {
	if err := q.rejectUnconsumed(nil); err != nil {
		return nil, err
	}
	r, parent, err := q.lookup()
	if err != nil {
		return nil, err
	}
	var bytes int64
	if err := q.e.store.db.QueryRow(`SELECT coalesce(sum(a.size),0) FROM aws_codeartifact_assets a
 JOIN aws_codeartifact_versions v ON v.id=a.version JOIN aws_codeartifact_packages p ON p.id=v.package
 WHERE p.region=? AND p.domain=?`, r.Region, r.Name).Scan(&bytes); err != nil {
		return nil, err
	}
	var repositories int
	if err := q.e.store.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind='repository' AND parent=?",
		r.Service, r.Region, r.ID).Scan(&repositories); err != nil {
		return nil, err
	}
	document := map[string]any{}
	for key, value := range r.Document {
		document[key] = value
	}
	document["assetSizeBytes"], document["repositoryCount"] = bytes, int64(repositories)
	r.Document = document
	return q.output(r, parent), nil
}
