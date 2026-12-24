package catalog

import (
	"cmp"
	"database/sql"
	"errors"
	"slices"
	"unicode/utf8"
)

// slAwsSource is one natively supported AWS log source enabled for an
// account in a Region. An empty version means the request named none.
type slAwsSource struct {
	region, name, account, version string
	seq                            int64
}

// slCustomSource is one third-party custom log source of a Region.
type slCustomSource struct {
	region, name, version string
	document              map[string]any
	seq                   int64
}

func slAwsSources(db querier, region string) ([]slAwsSource, error) {
	rows, err := db.Query("SELECT region,source,account,version,seq FROM aws_securitylake_aws_sources WHERE region=? ORDER BY seq", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []slAwsSource
	for rows.Next() {
		var s slAwsSource
		if err := rows.Scan(&s.region, &s.name, &s.account, &s.version, &s.seq); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func slCustomSources(db querier, region string) ([]slCustomSource, error) {
	rows, err := db.Query("SELECT region,name,version,document,seq FROM aws_securitylake_custom_sources WHERE region=? ORDER BY seq", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []slCustomSource
	for rows.Next() {
		var s slCustomSource
		var document string
		if err := rows.Scan(&s.region, &s.name, &s.version, &document, &s.seq); err != nil {
			return nil, err
		}
		if s.document, err = slDecode(document); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (s slAwsSource) resource() map[string]any {
	out := map[string]any{"sourceName": s.name}
	if s.version != "" {
		out["sourceVersion"] = s.version
	}
	return map[string]any{"awsLogSource": out}
}

func (s slCustomSource) resource() map[string]any {
	out := map[string]any{"sourceName": s.name}
	if s.version != "" {
		out["sourceVersion"] = s.version
	}
	return map[string]any{"customLogSource": out}
}

// slTriple is one (Region, source, account) of an AWS log source request.
type slTriple struct{ region, name, account, version string }

// slAwsRequest expands CreateAwsLogSource and DeleteAwsLogSource input into
// triples of the simulator account and the list of other accounts, which
// cannot be enabled because they are not in an organization with it.
func (q *request) slAwsRequest() ([]slTriple, []any, []string, error) {
	var triples []slTriple
	var failed []any
	var regions []string
	for _, item := range slList(q.input["sources"]) {
		config := slObject(item)
		name, version := slString(config["sourceName"]), slString(config["sourceVersion"])
		if version != "" && version != "latest" && !slices.Contains(slVersions[name], version) {
			return nil, nil, nil, slBad("The User Guide documents %s in source versions %v; %s is not one of them.", name, slVersions[name], version)
		}
		accounts := []string{q.e.cfg.Account}
		if items := slList(config["accounts"]); len(items) > 0 {
			accounts = nil
			for _, account := range items {
				accounts = append(accounts, slString(account))
			}
		}
		for _, r := range slList(config["regions"]) {
			region := slString(r)
			if err := q.slServed(region); err != nil {
				return nil, nil, nil, err
			}
			if !slices.Contains(regions, region) {
				regions = append(regions, region)
			}
			for _, account := range accounts {
				if account != q.e.cfg.Account {
					if !slices.Contains(failed, any(account)) {
						failed = append(failed, account)
					}
					continue
				}
				t := slTriple{region, name, account, version}
				if slices.ContainsFunc(triples, func(o slTriple) bool { return o.region == region && o.name == name }) {
					return nil, nil, nil, slBad("The source %s is named more than once for %s.", name, region)
				}
				triples = append(triples, t)
			}
		}
	}
	return triples, failed, regions, nil
}

// slAwsSourceWrite implements CreateAwsLogSource and DeleteAwsLogSource.
func (q *request) slAwsSourceWrite() (map[string]any, error) {
	triples, failed, regions, err := q.slAwsRequest()
	if err != nil {
		return nil, err
	}
	for _, region := range regions {
		if err := q.authorize(q.slLakeARN(region)); err != nil {
			return nil, err
		}
	}
	create := q.op.Name == "CreateAwsLogSource"
	err = q.slTx(func(tx *sql.Tx) error {
		for _, t := range triples {
			var version string
			err := tx.QueryRow("SELECT version FROM aws_securitylake_aws_sources WHERE region=? AND source=? AND account=?", t.region, t.name, t.account).Scan(&version)
			missing := errors.Is(err, sql.ErrNoRows)
			if err != nil && !missing {
				return err
			}
			if !create {
				if missing || t.version != "" && t.version != version {
					return slNotFound("The source "+t.name+" is not enabled in "+t.region+" with that version.", t.name)
				}
				if _, err := tx.Exec("DELETE FROM aws_securitylake_aws_sources WHERE region=? AND source=? AND account=?", t.region, t.name, t.account); err != nil {
					return err
				}
				if t.name == slTrailSource {
					if err := q.slStopCollection(tx, t.region); err != nil {
						return err
					}
				}
				continue
			}
			if err := q.slNeedLake(tx, t.region); err != nil {
				return err
			}
			if !missing {
				if version != t.version {
					return slConflict("The source "+t.name+" is already enabled in "+t.region+" with another version; delete it first.", t.name)
				}
				continue
			}
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO aws_securitylake_aws_sources(region,source,account,version,seq) VALUES(?,?,?,?,?)", t.region, t.name, t.account, t.version, seq); err != nil {
				return err
			}
			if q.e.slCollects(t.name, t.version) {
				if err := q.slStopCollection(tx, t.region); err != nil {
					return err
				}
				if err := q.slStartCollection(tx, t.region); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(failed) > 0 {
		out["failed"] = failed
	}
	return q.slOutput(out)
}

// slCreateCustomSource implements CreateCustomLogSource in the request's Region.
func (q *request) slCreateCustomSource() (map[string]any, error) {
	name, version := slString(q.input["sourceName"]), slString(q.input["sourceVersion"])
	if utf8.RuneCountInString(name) > slCustomNameMax {
		return nil, slBad("A custom source name has at most %d characters.", slCustomNameMax)
	}
	config := slObject(q.input["configuration"])
	if err := q.authorize(q.slLakeARN(q.region)); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", slString(slObject(config["crawlerConfiguration"])["roleArn"])); err != nil {
		return nil, err
	}
	document := map[string]any{"configuration": stored(config)}
	if classes, ok := q.input["eventClasses"]; ok {
		document["eventClasses"] = stored(classes)
	}
	text, err := slJSON(document)
	if err != nil {
		return nil, err
	}
	err = q.slTx(func(tx *sql.Tx) error {
		if err := q.slNeedLake(tx, q.region); err != nil {
			return err
		}
		var taken, total int
		if err := tx.QueryRow("SELECT count(*) FILTER (WHERE region=? AND name=?), count(*) FROM aws_securitylake_custom_sources", q.region, name).Scan(&taken, &total); err != nil {
			return err
		}
		if taken > 0 {
			return slConflict("A custom source named "+name+" already exists in this Region.", name)
		}
		if total >= slCustomSourceQuota {
			return slBad("An account holds at most %d custom log sources.", slCustomSourceQuota)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO aws_securitylake_custom_sources(region,name,version,document,seq,created) VALUES(?,?,?,?,?,?)", q.region, name, version, text, seq, q.slStamp())
		return err
	})
	if err != nil {
		return nil, err
	}
	source := slCustomSource{name: name, version: version}.resource()["customLogSource"]
	return q.slOutput(map[string]any{"source": source})
}

// slDeleteCustomSource implements DeleteCustomLogSource. A sourceVersion that
// is given must be the stored one.
func (q *request) slDeleteCustomSource() (map[string]any, error) {
	name, version := slString(q.input["sourceName"]), slString(q.input["sourceVersion"])
	if err := q.authorize(q.slLakeARN(q.region)); err != nil {
		return nil, err
	}
	err := q.slTx(func(tx *sql.Tx) error {
		var stored string
		err := tx.QueryRow("SELECT version FROM aws_securitylake_custom_sources WHERE region=? AND name=?", q.region, name).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) || err == nil && version != "" && version != stored {
			return slNotFound("No custom source "+name+" with that version exists in this Region.", name)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM aws_securitylake_custom_sources WHERE region=? AND name=?", q.region, name)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// slAccountWanted applies an optional accounts filter to the simulator account.
func (q *request) slAccountWanted() bool {
	items := slList(q.input["accounts"])
	return len(items) == 0 || slices.Contains(items, any(q.e.cfg.Account))
}

// slGetSources implements GetDataLakeSources for the request's Region. Nobody
// but the provider writes the records of a custom source, so its status is
// NOT_COLLECTING.
func (q *request) slGetSources() (map[string]any, error) {
	arn := q.slLakeARN(q.region)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := q.slNeedLake(tx, q.region); err != nil {
		return nil, err
	}
	bucketARN, err := slBucketARN(tx, q.region)
	if err != nil {
		return nil, err
	}
	var items []any
	var positions []int64
	if q.slAccountWanted() {
		awsSources, err := slAwsSources(tx, q.region)
		if err != nil {
			return nil, err
		}
		custom, err := slCustomSources(tx, q.region)
		if err != nil {
			return nil, err
		}
		for _, s := range awsSources {
			status, err := q.slSourceStatus(tx, s, bucketARN)
			if err != nil {
				return nil, err
			}
			items = append(items, map[string]any{"account": s.account, "sourceName": s.name, "sourceStatuses": []any{map[string]any{"status": status}}})
			positions = append(positions, s.seq)
		}
		for _, s := range custom {
			item := map[string]any{"account": q.e.cfg.Account, "sourceName": s.name, "sourceStatuses": []any{map[string]any{"status": "NOT_COLLECTING"}}}
			if classes, ok := s.document["eventClasses"]; ok {
				item["eventClasses"] = classes
			}
			items = append(items, item)
			positions = append(positions, s.seq)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// AWS and custom sources share one sequence, so the page follows creation order.
	order := make([]int, len(items))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(positions[a], positions[b]) })
	sortedItems, sortedPositions := make([]any, len(items)), make([]int64, len(items))
	for i, at := range order {
		sortedItems[i], sortedPositions[i] = items[at], positions[at]
	}
	page, next, err := q.slPage(sortedItems, sortedPositions, fingerprint(q.input, "nextToken", "maxResults"))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"dataLakeArn": arn, "dataLakeSources": page}
	if next != "" {
		out["nextToken"] = next
	}
	return q.slOutput(out)
}

// slSourceWanted applies ListLogSources' sources filter. A filter element
// names a source and, optionally, its version.
func (q *request) slSourceWanted(resource map[string]any) bool {
	filters := slList(q.input["sources"])
	if len(filters) == 0 {
		return true
	}
	for _, f := range filters {
		for _, kind := range []string{"awsLogSource", "customLogSource"} {
			want, have := slObject(slObject(f)[kind]), slObject(resource[kind])
			if want == nil || have == nil || slString(want["sourceName"]) != slString(have["sourceName"]) {
				continue
			}
			if version, ok := want["sourceVersion"]; !ok || version == have["sourceVersion"] {
				return true
			}
		}
	}
	return false
}

// slListSources implements ListLogSources: one entry per Region of the
// simulator account. Without regions it lists the request's Region (a
// simulator choice).
func (q *request) slListSources() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	regions := []string{q.region}
	if items := slList(q.input["regions"]); len(items) > 0 {
		regions = nil
		for _, item := range items {
			if region := slString(item); !slices.Contains(regions, region) {
				regions = append(regions, region)
			}
		}
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var groups []any
	var positions []int64
	if q.slAccountWanted() {
		for i, region := range regions {
			awsSources, err := slAwsSources(tx, region)
			if err != nil {
				return nil, err
			}
			custom, err := slCustomSources(tx, region)
			if err != nil {
				return nil, err
			}
			sources := []any{}
			for _, s := range awsSources {
				if resource := s.resource(); q.slSourceWanted(resource) {
					sources = append(sources, resource)
				}
			}
			for _, s := range custom {
				if resource := s.resource(); q.slSourceWanted(resource) {
					sources = append(sources, resource)
				}
			}
			if len(sources) > 0 {
				groups = append(groups, map[string]any{"account": q.e.cfg.Account, "region": region, "sources": sources})
				positions = append(positions, int64(i+1))
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	page, next, err := q.slPage(groups, positions, fingerprint(q.input, "nextToken", "maxResults"))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"sources": page}
	if next != "" {
		out["nextToken"] = next
	}
	return q.slOutput(out)
}
