package catalog

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// ibSource holds the rows a new pipeline or image refers to.
type ibSource struct {
	recipe, infrastructure row
	distribution           *row
}

func (q *request) ibLoadSource(db querier, recipe, infrastructure, distribution string) (ibSource, error) {
	var s ibSource
	load := func(kind, label, arn string) (row, error) {
		r, err := findARN(db, "imagebuilder", arn)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Region != q.region || r.Kind != kind) {
			return row{}, ibRefuse("InvalidRequestException", "The %s %s does not exist.", label, arn)
		}
		return r, err
	}
	var err error
	if s.recipe, err = load("imageRecipe", "image recipe", recipe); err != nil {
		return s, err
	}
	if s.infrastructure, err = load("infrastructureConfiguration", "infrastructure configuration", infrastructure); err != nil {
		return s, err
	}
	if distribution != "" {
		d, err := load("distributionConfiguration", "distribution configuration", distribution)
		if err != nil {
			return s, err
		}
		s.distribution = &d
	}
	return s, nil
}

func ibCreatePipeline(q *request) (map[string]any, error) {
	name := q.input["name"].(string)
	arn, err := q.ibCreate("imagePipeline", q.ibARN("imagePipeline", name), func(tx *sql.Tx) (row, error) {
		r := row{Service: "imagebuilder", Region: q.region, Kind: "imagePipeline", ID: name, Name: name, ARN: q.ibARN("imagePipeline", name), Tags: ibTags(q)}
		source, err := q.ibLoadSource(tx, q.input["imageRecipeArn"].(string), q.input["infrastructureConfigurationArn"].(string), dataText(q.input["distributionConfigurationArn"]))
		if err != nil {
			return r, err
		}
		doc := map[string]any{"arn": r.ARN, "imagePipelineArn": r.ARN, "name": name,
			"imageRecipeArn": source.recipe.ARN, "infrastructureConfigurationArn": source.infrastructure.ARN,
			"status": "ENABLED", "dateCreated": q.ibStamp()}
		if platform, ok := source.recipe.Document["platform"]; ok {
			doc["platform"] = platform
		}
		if source.distribution != nil {
			doc["distributionConfigurationArn"] = source.distribution.ARN
		}
		for _, member := range []string{"description", "imageTestsConfiguration", "enhancedImageMetadataEnabled", "status"} {
			if v, ok := q.input[member]; ok {
				doc[member] = stored(v)
			}
		}
		r.Document = doc
		return r, nil
	})
	if err != nil {
		return nil, err
	}
	return q.ibEncode(map[string]any{"clientToken": q.input["clientToken"], "imagePipelineArn": arn})
}

// ibBuildSchema keeps, per Region and recipe version (the "name/version/"
// prefix of its images), the highest build number ever issued, so deleting
// the newest image never hands its number, and its ARN, to the next build.
const ibBuildSchema = `CREATE TABLE IF NOT EXISTS aws_imagebuilder_builds(
 region TEXT NOT NULL, prefix TEXT NOT NULL, last INTEGER NOT NULL CHECK(last > 0),
 PRIMARY KEY(region, prefix))`

// ibNextBuild returns the build number a new image of this recipe receives:
// one more than the highest number issued, whether or not that image remains.
// Images stored before the mark existed count through their rows.
func ibNextBuild(db querier, region, prefix string) (int, error) {
	builds, err := list(db, "imagebuilder", region, "image", "")
	if err != nil {
		return 0, err
	}
	var last int
	err = db.QueryRow("SELECT last FROM aws_imagebuilder_builds WHERE region=? AND prefix=?", region, prefix).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	next := last + 1
	for _, b := range builds {
		if strings.HasPrefix(b.ID, prefix) && ibBuild(b) >= next {
			next = ibBuild(b) + 1
		}
	}
	return next, nil
}

// ibImageTarget is the IAM resource of the image a recipe would produce next.
// An ARN that is not a recipe of this Region is evaluated on the image family.
// A retry whose client token already answered is evaluated on the image the
// first request created, which is the image the retry returns.
func (q *request) ibImageTarget(recipe string) (string, error) {
	if arn, err := q.ibReplayedImage(); err != nil || arn != "" {
		return arn, err
	}
	id, ok := q.ibParse("imageRecipe", recipe)
	if !ok || len(strings.Split(id, "/")) != 2 {
		return q.ibARN("image", "*"), nil
	}
	next, err := ibNextBuild(q.e.store.db, q.region, id+"/")
	if err != nil {
		return "", err
	}
	return q.ibARN("image", id+"/"+strconv.Itoa(next)), nil
}

// ibReplayedImage is the image an earlier request of this operation created
// with the same client token and parameters, or "". It reads outside the write
// transaction, which looks the token up again and refuses a different answer.
func (q *request) ibReplayedImage() (string, error) {
	token, _ := q.input["clientToken"].(string)
	if token == "" {
		return "", nil
	}
	var previous, arn string
	err := q.e.store.db.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		"imagebuilder", q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && previous != fingerprint(q.input, "clientToken") {
		// A changed request is evaluated as a new build and refused as a mismatch.
		return "", nil
	}
	return arn, err
}

// ibBuildImage stores a new image build version. target is the build ARN that
// was authorized; a concurrent build that took the number makes the request
// fail rather than create an image that was not authorized.
func (q *request) ibBuildImage(target string, pipeline *row, recipe, infrastructure, distribution string, tags map[string]string, tests, enhanced any) (string, error) {
	token, _ := q.input["clientToken"].(string)
	sum := fingerprint(q.input, "clientToken")
	var arn string
	err := q.commit(func(tx *sql.Tx) error {
		replay, err := q.ibReplay(tx, token, sum)
		if err == nil && replay != "" && replay != target {
			return &fault{kind: "conflict", code: "ResourceInUseException", message: "Another request used this client token during the request; retry it."}
		}
		if err != nil || replay != "" {
			arn = replay
			return err
		}
		if pipeline != nil {
			// The pipeline that was authorized must still be the same row: a
			// delete and re-create between the read and this transaction is a new pipeline.
			current, err := findARN(tx, "imagebuilder", pipeline.ARN)
			if errors.Is(err, sql.ErrNoRows) {
				return ibNotFound("image pipeline " + pipeline.ARN)
			}
			if err != nil {
				return err
			}
			if current.Seq != pipeline.Seq || current.Generation != pipeline.Generation {
				return &fault{kind: "conflict", code: "ResourceInUseException", message: "The image pipeline changed during the request; retry it."}
			}
		}
		s, err := q.ibLoadSource(tx, recipe, infrastructure, distribution)
		if err != nil {
			return err
		}
		version, _ := s.recipe.Document["version"].(string)
		prefix := s.recipe.Name + "/" + version + "/"
		build, err := ibNextBuild(tx, q.region, prefix)
		if err != nil {
			return err
		}
		id := prefix + strconv.Itoa(build)
		r := row{Service: "imagebuilder", Region: q.region, Kind: "image", ID: id, Name: s.recipe.Name, ARN: q.ibARN("image", id), Tags: tags}
		if r.ARN != target {
			return &fault{kind: "conflict", code: "ResourceInUseException", message: "Another image took the build number of this request; retry it."}
		}
		doc := map[string]any{"arn": r.ARN, "imageBuildVersionArn": r.ARN, "type": "AMI", "name": s.recipe.Name, "version": version,
			"imageRecipe": q.ibView(s.recipe), "infrastructureConfiguration": q.ibView(s.infrastructure),
			"dateCreated": q.ibStamp(), "buildType": "USER_INITIATED", "imageSource": "CUSTOM", "localTestsEnabled": true}
		if platform, ok := s.recipe.Document["platform"]; ok {
			doc["platform"] = platform
		}
		if s.distribution != nil {
			doc["distributionConfiguration"] = q.ibView(*s.distribution)
		}
		if tests != nil {
			doc["imageTestsConfiguration"] = stored(tests)
			if cfg, ok := tests.(map[string]any); ok && cfg["imageTestsEnabled"] == false {
				doc["localTestsEnabled"] = false
			}
		}
		if enhanced != nil {
			doc["enhancedImageMetadataEnabled"] = stored(enhanced)
		}
		if pipeline != nil {
			doc["sourcePipelineArn"] = pipeline.ARN
			doc["sourcePipelineName"] = pipeline.Name
		}
		r.Document = doc
		if err := insertNewResource(tx, q.ibRes("image"), &r, nil); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO aws_imagebuilder_builds VALUES(?,?,?) ON CONFLICT(region, prefix) DO UPDATE SET last=max(last, excluded.last)", q.region, prefix, build); err != nil {
			return err
		}
		if err := q.ibRecord(tx, token, sum, r.ARN); err != nil {
			return err
		}
		arn = r.ARN
		return nil
	})
	return arn, err
}

func ibCreateImage(q *request) (map[string]any, error) {
	recipe := q.input["imageRecipeArn"].(string)
	target, err := q.ibImageTarget(recipe)
	if err != nil {
		return nil, err
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	arn, err := q.ibBuildImage(target, nil, recipe, q.input["infrastructureConfigurationArn"].(string),
		dataText(q.input["distributionConfigurationArn"]), ibTags(q), q.input["imageTestsConfiguration"], q.input["enhancedImageMetadataEnabled"])
	if err != nil {
		return nil, err
	}
	return q.ibEncode(map[string]any{"clientToken": q.input["clientToken"], "imageBuildVersionArn": arn})
}

// ibPipeline resolves a pipeline of this Region after an IAM decision.
func (q *request) ibPipeline(arn string) (row, error) {
	return q.ibLookup("imagePipeline", "image pipeline", arn)
}

// ibLookup returns the row of kind that arn names in this Region after
// authorizing the caller on it. A missing row is authorized on the ARN as
// given, so a denied caller learns nothing about what exists.
func (q *request) ibLookup(kind, label, arn string) (row, error) {
	found, err := findARN(q.e.store.db, "imagebuilder", arn)
	if err == nil && (found.Region != q.region || found.Kind != kind) {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		if err := q.authorize(arn); err != nil {
			return row{}, err
		}
		return row{}, ibNotFound(label + " " + arn)
	}
	if err != nil {
		return row{}, err
	}
	if err := q.authorize(found.ARN); err != nil {
		return row{}, err
	}
	return found, nil
}

func ibStartPipeline(q *request) (map[string]any, error) {
	p, err := q.ibPipeline(q.input["imagePipelineArn"].(string))
	if err != nil {
		return nil, err
	}
	// A manual start does not depend on whether the pipeline is enabled for
	// automatic executions. The local simulator does not run a scheduler.
	recipe := dataText(p.Document["imageRecipeArn"])
	target, err := q.ibImageTarget(recipe)
	if err != nil {
		return nil, err
	}
	arn, err := q.ibBuildImage(target, &p, recipe, dataText(p.Document["infrastructureConfigurationArn"]),
		dataText(p.Document["distributionConfigurationArn"]), ibTags(q), p.Document["imageTestsConfiguration"], p.Document["enhancedImageMetadataEnabled"])
	if err != nil {
		return nil, err
	}
	return q.ibEncode(map[string]any{"clientToken": q.input["clientToken"], "imageBuildVersionArn": arn})
}

// ---- updates ----

// Update requests replace the configuration: an updatable member left out of
// the request is removed, as in the Image Builder API, while the name, ARN,
// creation time and tags stay.
var (
	ibPipelineUpdatable = []string{"description", "imageRecipeArn", "infrastructureConfigurationArn", "distributionConfigurationArn",
		"imageTestsConfiguration", "enhancedImageMetadataEnabled", "status", "platform"}
	ibInfrastructureUpdatable = []string{"description", "instanceTypes", "instanceProfileName", "securityGroupIds", "subnetId", "logging",
		"keyPair", "terminateInstanceOnFailure", "snsTopicArn", "resourceTags", "instanceMetadataOptions", "placement"}
)

// ibUpdate stores the document that build derives from r, unless the client
// token already answered an identical request, and answers with the ARN.
// The row was read and authorized before; a concurrent change, deletion or
// re-creation makes updateRow fail instead of overwriting the newer row.
func (q *request) ibUpdate(r row, build func(tx *sql.Tx, doc map[string]any) error) (string, error) {
	token, _ := q.input["clientToken"].(string)
	sum := fingerprint(q.input, "clientToken")
	var arn string
	err := q.commit(func(tx *sql.Tx) error {
		replay, err := q.ibReplay(tx, token, sum)
		if err != nil || replay != "" {
			arn = replay
			return err
		}
		doc := ibClone(r.Document)
		if err := build(tx, doc); err != nil {
			return err
		}
		doc["dateUpdated"] = q.ibStamp()
		r.Document = doc
		if err := updateRow(tx, r); err != nil {
			return err
		}
		if err := q.ibRecord(tx, token, sum, r.ARN); err != nil {
			return err
		}
		arn = r.ARN
		return nil
	})
	return arn, err
}

func ibUpdatePipeline(q *request) (map[string]any, error) {
	p, err := q.ibPipeline(q.input["imagePipelineArn"].(string))
	if err != nil {
		return nil, err
	}
	recipe := q.input["imageRecipeArn"].(string)
	infrastructure := q.input["infrastructureConfigurationArn"].(string)
	distribution := dataText(q.input["distributionConfigurationArn"])
	// Check referenced ARNs before resolving them or looking up a replay token.
	for _, dependency := range []struct{ action, arn string }{
		{"imagebuilder:GetImageRecipe", recipe},
		{"imagebuilder:GetInfrastructureConfiguration", infrastructure},
		{"imagebuilder:GetDistributionConfiguration", distribution},
	} {
		if dependency.arn != "" {
			if err := q.authorizeAction(dependency.action, dependency.arn); err != nil {
				return nil, err
			}
		}
	}
	arn, err := q.ibUpdate(p, func(tx *sql.Tx, doc map[string]any) error {
		source, err := q.ibLoadSource(tx, recipe, infrastructure, distribution)
		if err != nil {
			return err
		}
		for _, member := range ibPipelineUpdatable {
			delete(doc, member)
		}
		doc["imageRecipeArn"], doc["infrastructureConfigurationArn"], doc["status"] = source.recipe.ARN, source.infrastructure.ARN, "ENABLED"
		if platform, ok := source.recipe.Document["platform"]; ok {
			doc["platform"] = platform
		}
		if source.distribution != nil {
			doc["distributionConfigurationArn"] = source.distribution.ARN
		}
		for _, member := range []string{"description", "imageTestsConfiguration", "enhancedImageMetadataEnabled", "status"} {
			if v, ok := q.input[member]; ok {
				doc[member] = stored(v)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.ibEncode(map[string]any{"clientToken": q.input["clientToken"], "imagePipelineArn": arn})
}

func ibUpdateInfrastructure(q *request) (map[string]any, error) {
	r, err := q.ibLookup("infrastructureConfiguration", "infrastructure configuration", q.input["infrastructureConfigurationArn"].(string))
	if err != nil {
		return nil, err
	}
	arn, err := q.ibUpdate(r, func(_ *sql.Tx, doc map[string]any) error {
		for _, member := range ibInfrastructureUpdatable {
			delete(doc, member)
			if v, ok := q.input[member]; ok {
				doc[member] = stored(v)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.ibEncode(map[string]any{"clientToken": q.input["clientToken"], "infrastructureConfigurationArn": arn})
}

// ---- reading images ----

// ibState evaluates the lifecycle on the engine clock. Nothing is written when
// time passes: a restart or a late read gives the same answer.
func (q *request) ibState(r row) map[string]any {
	if _, cancelled := r.Document["localCancelledAt"]; cancelled {
		return map[string]any{"status": "CANCELLED", "reason": "The creation was cancelled."}
	}
	stages := []string{"PENDING", "CREATING", "BUILDING"}
	if r.Document["localTestsEnabled"] != false {
		stages = append(stages, "TESTING")
	}
	stages = append(stages, "DISTRIBUTING", "INTEGRATING")
	created, err := time.Parse(time.RFC3339Nano, dateText(r.Document["dateCreated"]))
	if err != nil {
		return map[string]any{"status": "FAILED", "reason": "The stored creation time is not valid."}
	}
	elapsed := q.now().Sub(created)
	if elapsed < 0 {
		elapsed = 0
	}
	if n := int(elapsed / ibStage); n < len(stages) {
		return map[string]any{"status": stages[n]}
	}
	return map[string]any{"status": "AVAILABLE", "reason": "The simulator tracked a local lifecycle; no image was built and no AMI exists."}
}

func dateText(v any) string { s, _ := v.(string); return s }

func (q *request) ibImageView(r row) map[string]any {
	view := q.ibView(r)
	view["state"] = q.ibState(r)
	return view
}

func ibGetImage(q *request) (map[string]any, error) {
	r, err := q.ibVersioned("image", q.input["imageBuildVersionArn"].(string), 3)
	if err != nil {
		return nil, err
	}
	return q.ibEncode(map[string]any{"image": q.ibImageView(r)})
}

func ibListImages(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, "imagebuilder", q.region, "image", "")
	if err != nil {
		return nil, err
	}
	return q.ibPage(ibVersions(rows, 2), "images", "imageVersionList", func(r row) map[string]any {
		view := q.ibView(r)
		view["arn"] = strings.TrimSuffix(r.ARN, "/"+strconv.Itoa(ibBuild(r)))
		view["owner"] = q.e.cfg.Account
		return view
	})
}

func (q *request) ibSummary(r row) map[string]any {
	view := q.ibImageView(r)
	view["owner"] = q.e.cfg.Account
	return view
}

func ibListImageBuilds(q *request) (map[string]any, error) {
	arn, scoped := q.input["imageVersionArn"].(string)
	target := arn + "/*"
	if !scoped {
		arn, target = "all", q.ibARN("image", "*/*/*")
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	all, err := list(q.e.store.db, "imagebuilder", q.region, "image", "")
	if err != nil {
		return nil, err
	}
	rows := []row{}
	id, ok := q.ibParse("image", arn)
	for _, r := range all {
		if !scoped || ok && strings.HasPrefix(r.ID, id+"/") {
			rows = append(rows, r)
		}
	}
	return q.ibPage(rows, arn, "imageSummaryList", q.ibSummary)
}

func ibListPipelineImages(q *request) (map[string]any, error) {
	p, err := q.ibPipeline(q.input["imagePipelineArn"].(string))
	if err != nil {
		return nil, err
	}
	all, err := list(q.e.store.db, "imagebuilder", q.region, "image", "")
	if err != nil {
		return nil, err
	}
	rows := []row{}
	for _, r := range all {
		if r.Document["sourcePipelineArn"] == p.ARN {
			rows = append(rows, r)
		}
	}
	return q.ibPage(rows, p.ARN, "imageSummaryList", q.ibSummary)
}

// ---- cancelling and deleting images ----

func ibCancelImage(q *request) (map[string]any, error) {
	r, err := q.ibVersioned("image", q.input["imageBuildVersionArn"].(string), 3)
	if err != nil {
		return nil, err
	}
	token, _ := q.input["clientToken"].(string)
	sum := fingerprint(q.input, "clientToken")
	var arn string
	err = q.commit(func(tx *sql.Tx) error {
		replay, err := q.ibReplay(tx, token, sum)
		if err != nil || replay != "" {
			arn = replay
			return err
		}
		if status := q.ibState(r)["status"]; ibNonImage[status.(string)] {
			return ibRefuse("InvalidRequestException", "The image is in the terminal status %s and cannot be cancelled.", status)
		}
		r.Document = ibClone(r.Document)
		r.Document["localCancelledAt"] = q.ibStamp()
		if err := updateRow(tx, r); err != nil {
			return err
		}
		if err := q.ibRecord(tx, token, sum, r.ARN); err != nil {
			return err
		}
		arn = r.ARN
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.ibEncode(map[string]any{"clientToken": q.input["clientToken"], "imageBuildVersionArn": arn})
}

func ibDeleteImage(q *request) (map[string]any, error) {
	r, err := q.ibVersioned("image", q.input["imageBuildVersionArn"].(string), 3)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if status := q.ibState(r)["status"]; !ibNonImage[status.(string)] {
			return &fault{kind: "dependents", code: "ResourceDependencyException", message: "The image is still being created (" + status.(string) + "); cancel it first."}
		}
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.ibEncode(map[string]any{"imageBuildVersionArn": r.ARN})
}
