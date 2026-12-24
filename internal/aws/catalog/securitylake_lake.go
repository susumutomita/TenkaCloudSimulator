package catalog

import (
	"database/sql"
	"errors"
	"slices"
)

// slLake is one stored data lake configuration of a Region.
type slLake struct {
	region   string
	document map[string]any
	tags     map[string]string
	created  string
}

func slReadLake(tx querier, region string) (*slLake, error) {
	var document, tags, created string
	err := tx.QueryRow("SELECT document,tags,created FROM aws_securitylake_lakes WHERE region=?", region).Scan(&document, &tags, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	l := &slLake{region: region, created: created}
	if l.document, err = slDecode(document); err != nil {
		return nil, err
	}
	if l.tags, err = slTags(tags); err != nil {
		return nil, err
	}
	return l, nil
}

func (q *request) slLakeView(l *slLake) map[string]any {
	view := map[string]any{}
	for _, key := range []string{"encryptionConfiguration", "lifecycleConfiguration", "replicationConfiguration", "createStatus", "updateStatus", "s3BucketArn"} {
		if value, ok := l.document[key]; ok {
			view[key] = value
		}
	}
	view["region"], view["dataLakeArn"] = l.region, q.slLakeARN(l.region)
	return view
}

// slConfigurations validates the configurations member of CreateDataLake and
// UpdateDataLake: served Regions, each named once.
func (q *request) slConfigurations() ([]map[string]any, error) {
	var out []map[string]any
	seen := map[string]bool{}
	for _, item := range slList(q.input["configurations"]) {
		config := slObject(item)
		region := slString(config["region"])
		if err := q.slServed(region); err != nil {
			return nil, err
		}
		if seen[region] {
			return nil, slBad("The Region %s is configured more than once.", region)
		}
		seen[region] = true
		out = append(out, config)
	}
	return out, nil
}

// slWriteLakes implements the upsert of CreateDataLake and UpdateDataLake. A
// member a configuration omits keeps its stored value, as UpdateDataLake
// documents for encryptionConfiguration; a new data lake uses S3-managed
// encryption.
func (q *request) slWriteLakes() (map[string]any, error) {
	configs, err := q.slConfigurations()
	if err != nil {
		return nil, err
	}
	tags, err := slTagMap(q.input["tags"])
	if err != nil {
		return nil, err
	}
	create := q.op.Name == "CreateDataLake"
	for _, config := range configs {
		if err := q.authorize(q.slLakeARN(slString(config["region"]))); err != nil {
			return nil, err
		}
	}
	roles := []string{}
	if role := slString(q.input["metaStoreManagerRoleArn"]); role != "" {
		roles = append(roles, role)
	}
	for _, config := range configs {
		if role := slString(slObject(config["replicationConfiguration"])["roleArn"]); role != "" && !slices.Contains(roles, role) {
			roles = append(roles, role)
		}
	}
	for _, role := range roles {
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return nil, err
		}
	}
	if len(tags) > 0 {
		for _, config := range configs {
			if err := q.authorizeAction("securitylake:TagResource", q.slLakeARN(slString(config["region"]))); err != nil {
				return nil, err
			}
		}
	}
	requestID, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	var lakes []any
	err = q.slTx(func(tx *sql.Tx) error {
		lakes = nil
		for _, config := range configs {
			region := slString(config["region"])
			l, err := slReadLake(tx, region)
			if err != nil {
				return err
			}
			stamp := q.slStamp()
			if l == nil {
				l = &slLake{region: region, created: stamp, tags: map[string]string{},
					document: map[string]any{"createStatus": "COMPLETED", "encryptionConfiguration": map[string]any{"kmsKeyId": slS3ManagedKey}}}
			}
			for _, key := range []string{"encryptionConfiguration", "lifecycleConfiguration", "replicationConfiguration"} {
				if value, ok := config[key]; ok {
					l.document[key] = stored(value)
				}
			}
			if role, ok := q.input["metaStoreManagerRoleArn"]; ok {
				l.document["metaStoreManagerRoleArn"] = role
			}
			if !create {
				l.document["updateStatus"] = map[string]any{"requestId": requestID, "status": "COMPLETED"}
			}
			for key, value := range tags {
				l.tags[key] = value
			}
			if len(l.tags) > maxTagsPerResource {
				return slBad("A data lake holds at most %d tags.", maxTagsPerResource)
			}
			if err := q.slGiveBucket(tx, l); err != nil {
				return err
			}
			document, err := slJSON(l.document)
			if err != nil {
				return err
			}
			tagText, err := slJSON(l.tags)
			if err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO aws_securitylake_lakes(region,document,tags,created,updated) VALUES(?,?,?,?,?) ON CONFLICT(region) DO UPDATE SET document=excluded.document, tags=excluded.tags, updated=excluded.updated",
				region, document, tagText, l.created, stamp); err != nil {
				return err
			}
			lakes = append(lakes, q.slLakeView(l))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.slOutput(map[string]any{"dataLakes": lakes})
}

// slDeleteLakes disables Security Lake in the named Regions and stops the
// collection. Log sources, subscribers with their access, and the bucket stay,
// as DeleteDataLake retains existing settings and data. A data lake created
// later gets a new bucket, as the User Guide documents.
func (q *request) slDeleteLakes() (map[string]any, error) {
	var regions []string
	for _, item := range slList(q.input["regions"]) {
		region := slString(item)
		if slices.Contains(regions, region) {
			return nil, slBad("The Region %s is named more than once.", region)
		}
		regions = append(regions, region)
	}
	for _, region := range regions {
		if err := q.authorize(q.slLakeARN(region)); err != nil {
			return nil, err
		}
	}
	err := q.slTx(func(tx *sql.Tx) error {
		for _, region := range regions {
			gone, err := tx.Exec("DELETE FROM aws_securitylake_lakes WHERE region=?", region)
			if err != nil {
				return err
			}
			if n, err := gone.RowsAffected(); err != nil || n != 1 {
				if err != nil {
					return err
				}
				return slNotFound("Security Lake is not enabled in "+region+".", q.slLakeARN(region))
			}
			if err := q.slStopCollection(tx, region); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// slListLakes returns the data lakes of the requested Regions, or of the
// request's Region when none is named (a simulator choice; the reference does
// not say).
func (q *request) slListLakes() (map[string]any, error) {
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
	lakes := []any{}
	for _, region := range regions {
		l, err := slReadLake(q.e.store.db, region)
		if err != nil {
			return nil, err
		}
		if l != nil {
			lakes = append(lakes, q.slLakeView(l))
		}
	}
	return q.slOutput(map[string]any{"dataLakes": lakes})
}
