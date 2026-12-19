package catalog

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// miImageSet authorizes the operation on the data store ARN and then on the
// image set ARN, as the service authorization reference lists both resource
// types for image set operations, and returns the stored image set.
func (q *request) miImageSet(db querier) (row, error) {
	datastore, id := q.input["datastoreId"].(string), q.input["imageSetId"].(string)
	if err := q.authorize(q.miDatastoreARN(datastore)); err != nil {
		return row{}, err
	}
	arn := q.miImageSetARN(datastore, id)
	if err := q.authorize(arn); err != nil {
		return row{}, err
	}
	r, err := findARN(db, miModel, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, miNotFound("Image set %s does not exist in data store %s.", id, datastore)
	}
	return r, err
}

// miVersion reads the properties of one version of an image set.
func (q *request) miVersion(db querier, r row, version int) (map[string]any, error) {
	var workflow, created, updated string
	var forced bool
	err := db.QueryRow("SELECT workflow,created,updated,forced FROM aws_mi_versions WHERE arn=? AND version=?", r.ARN, version).
		Scan(&workflow, &created, &updated, &forced)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, miNotFound("Image set %s has no version %d.", r.ID, version)
	}
	if err != nil {
		return nil, err
	}
	props := map[string]any{"imageSetId": r.ID, "versionId": fmt.Sprint(version), "imageSetState": "ACTIVE",
		"imageSetWorkflowStatus": workflow, "createdAt": created, "updatedAt": updated, "isPrimary": r.Document["isPrimary"] == true}
	if forced {
		props["overrides"] = map[string]any{"forced": true}
	}
	return props, nil
}

// miVersionInput returns the version a request names, or 0 for the current one.
func miVersionInput(input map[string]any, member string) int {
	v, _ := input[member].(string)
	return atoiOr(v, -1)
}

func miGetImageSet(q *request) (map[string]any, error) {
	r, err := q.miImageSet(q.e.store.db)
	if err != nil {
		return nil, err
	}
	version := atoiOr(dataText(r.Document["versionId"]), 0)
	if _, ok := q.input["versionId"]; ok {
		version = miVersionInput(q.input, "versionId")
	}
	props, err := q.miVersion(q.e.store.db, r, version)
	if err != nil {
		return nil, err
	}
	props["datastoreId"], props["imageSetArn"] = r.Parent, r.ARN
	return q.miEncode(props)
}

func miGetMetadata(q *request) (map[string]any, error) {
	r, err := q.miImageSet(q.e.store.db)
	if err != nil {
		return nil, err
	}
	version := 0
	if _, ok := q.input["versionId"]; ok {
		version = miVersionInput(q.input, "versionId")
	}
	doc, err := q.miMetadata(q.e.store.db, r, version)
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(doc)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	return map[string]any{"imageSetMetadataBlob": buf.Bytes(), "contentType": "application/json", "contentEncoding": "gzip"}, nil
}

func miListVersions(q *request) (map[string]any, error) {
	r, err := q.miImageSet(q.e.store.db)
	if err != nil {
		return nil, err
	}
	current := atoiOr(dataText(r.Document["versionId"]), 0)
	var versions []any
	for v := current; v >= 1; v-- {
		props, err := q.miVersion(q.e.store.db, r, v)
		if err != nil {
			return nil, err
		}
		versions = append(versions, props)
	}
	page, next, err := miPage(versions, q.input, "versions:"+r.ARN+":"+fmt.Sprint(current), 50)
	if err != nil {
		return nil, err
	}
	// An image set always has at least one version.
	out := map[string]any{"imageSetPropertiesList": page}
	if next != "" {
		out["nextToken"] = next
	}
	return q.miEncode(out)
}

func miDeleteImageSet(q *request) (map[string]any, error) {
	r, err := q.miImageSet(q.e.store.db)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := deleteRow(tx, r); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM aws_mi_versions WHERE arn=?", r.ARN)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.miEncode(map[string]any{"datastoreId": r.Parent, "imageSetId": r.ID, "imageSetState": "LOCKED", "imageSetWorkflowStatus": "DELETING"})
}

// ---- updates ----

// miProtected are the identifying elements an update may change only with
// force on a non-primary image set, as the developer guide's "Updating image
// set metadata" page says.
var miProtected = map[string]bool{"StudyInstanceUID": true, "SeriesInstanceUID": true, "SOPInstanceUID": true, "StudyID": true}

func miUpdate(q *request) (map[string]any, error) {
	r, err := q.miImageSet(q.e.store.db)
	if err != nil {
		return nil, err
	}
	updates, _ := q.input["updateImageSetMetadataUpdates"].(map[string]any)
	force := q.input["force"] == true
	var result map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		current, err := findARN(tx, miModel, r.ARN)
		if errors.Is(err, sql.ErrNoRows) || err == nil && current.Seq != r.Seq {
			return miNotFound("Image set %s does not exist.", r.ID)
		}
		if err != nil {
			return err
		}
		if dataText(current.Document["versionId"]) != q.input["latestVersionId"] {
			return miConflict("latestVersionId %v is not the latest version %s.", q.input["latestVersionId"], current.Document["versionId"])
		}
		meta, err := q.miMetadata(tx, current, 0)
		if err != nil {
			return err
		}
		var next map[string]any
		if revert, ok := updates["revertToVersionId"].(string); ok {
			version := atoiOr(revert, -1)
			if version < 1 || version >= atoiOr(dataText(current.Document["versionId"]), 0) {
				return miInvalid("revertToVersionId must name an earlier version.")
			}
			if next, err = q.miMetadata(tx, current, version); err != nil {
				return err
			}
		} else {
			dicom, _ := updates["DICOMUpdates"].(map[string]any)
			if next, err = miApply(meta, dicom, current.Document["isPrimary"] == true, force); err != nil {
				return err
			}
		}
		if err := q.miNewVersion(tx, &current, next, "UPDATED", force); err != nil {
			return err
		}
		result = map[string]any{"datastoreId": current.Parent, "imageSetId": current.ID, "latestVersionId": current.Document["versionId"],
			"imageSetState": "LOCKED", "imageSetWorkflowStatus": "UPDATING", "createdAt": current.Document["createdAt"], "updatedAt": current.Document["updatedAt"]}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.miEncode(result)
}

// miCheckUpdate refuses DICOMUpdates without attributes and force with a
// revert. The engine already requires exactly one member of the union.
func miCheckUpdate(input map[string]any) error {
	updates, _ := input["updateImageSetMetadataUpdates"].(map[string]any)
	dicom, hasDICOM := updates["DICOMUpdates"].(map[string]any)
	_, hasRevert := updates["revertToVersionId"]
	switch {
	case hasDICOM && dicom["updatableAttributes"] == nil && dicom["removableAttributes"] == nil:
		return miInvalid("DICOMUpdates needs updatableAttributes or removableAttributes.")
	case hasRevert && input["force"] == true:
		return miInvalid("force does not apply to revertToVersionId.")
	}
	return nil
}

// miBlob reads a DICOMAttribute blob member, which the engine has decoded
// from base64: a JSON object in the image set metadata form.
func miBlob(v any) (map[string]any, error) {
	if v == nil {
		return nil, nil
	}
	raw, _ := v.([]byte)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, miInvalid("The DICOM update attributes must be a JSON object.")
	}
	return doc, nil
}

// miApply applies updatable and removable attributes to the Patient and
// Study levels and to existing series and instances.
func miApply(meta, dicom map[string]any, primary, force bool) (map[string]any, error) {
	out := miDeepCopy(meta)
	updatable, err := miBlob(dicom["updatableAttributes"])
	if err != nil {
		return nil, err
	}
	removable, err := miBlob(dicom["removableAttributes"])
	if err != nil {
		return nil, err
	}
	for _, change := range []struct {
		doc    map[string]any
		remove bool
	}{{updatable, false}, {removable, true}} {
		if change.doc == nil {
			continue
		}
		for key := range change.doc {
			if key != "SchemaVersion" && key != "Patient" && key != "Study" {
				return nil, miInvalid("Updates apply to Patient and Study; %s is not supported.", key)
			}
		}
		if p, ok := change.doc["Patient"]; ok {
			if err := miMerge(miMap(out["Patient"]), miMap(p), change.remove, primary, force); err != nil {
				return nil, err
			}
		}
		if s, ok := change.doc["Study"]; ok {
			study := miMap(s)
			outStudy := miMap(out["Study"])
			if err := miMerge(outStudy, map[string]any{"DICOM": study["DICOM"]}, change.remove, primary, force); err != nil {
				return nil, err
			}
			for uid, series := range miMap(study["Series"]) {
				target, ok := miMap(outStudy["Series"])[uid].(map[string]any)
				if !ok {
					return nil, miInvalid("Series %s is not in the image set.", uid)
				}
				ser := miMap(series)
				if err := miMerge(target, map[string]any{"DICOM": ser["DICOM"]}, change.remove, primary, force); err != nil {
					return nil, err
				}
				for sop, instance := range miMap(ser["Instances"]) {
					instances := miMap(target["Instances"])
					stored, ok := instances[sop].(map[string]any)
					if !ok {
						return nil, miInvalid("Instance %s is not in series %s.", sop, uid)
					}
					inst := miMap(instance)
					// Removing an instance takes force, as the guide says.
					if change.remove && len(inst) == 0 {
						if !force {
							return nil, miInvalid("Removing an instance needs force.")
						}
						delete(instances, sop)
						continue
					}
					if err := miMerge(stored, map[string]any{"DICOM": inst["DICOM"]}, change.remove, primary, force); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return out, nil
}

// miMerge applies the DICOM members of change to target["DICOM"].
func miMerge(target, change map[string]any, remove, primary, force bool) error {
	dicom, ok := change["DICOM"]
	if !ok || dicom == nil {
		return nil
	}
	values, ok := dicom.(map[string]any)
	if !ok {
		return miInvalid("DICOM must be a JSON object.")
	}
	stored := miMap(target["DICOM"])
	for key, value := range values {
		if miProtected[key] && (primary || !force) {
			return miInvalid("%s can be changed only with force on a non-primary image set.", key)
		}
		switch value.(type) {
		case string, nil, float64, int64:
		default:
			return miInvalid("%s must be a string, a number or null; sequence updates are not supported.", key)
		}
		if remove {
			if _, present := stored[key]; !present {
				return miInvalid("%s is not in the image set metadata.", key)
			}
			delete(stored, key)
			continue
		}
		if text, ok := value.(string); ok && (strings.ContainsRune(text, 0) || len(text) > 256) {
			return miInvalid("%s must be at most 256 characters without U+0000.", key)
		}
		stored[key] = value
	}
	target["DICOM"] = miNormalizeNumbers(stored)
	return nil
}

// ---- search ----

// miSearchFields maps search attributes to the stored row members.
var miSearchFields = map[string]string{"DICOMPatientId": "patientID", "DICOMAccessionNumber": "accessionNumber", "DICOMStudyId": "studyID",
	"DICOMStudyInstanceUID": "studyInstanceUID", "DICOMSeriesInstanceUID": "seriesInstanceUID"}

func miCheckSearch(input map[string]any) error {
	criteria, _ := input["searchCriteria"].(map[string]any)
	filters, _ := criteria["filters"].([]any)
	for _, f := range filters {
		filter := f.(map[string]any)
		values := filter["values"].([]any)
		attribute := ""
		// The engine requires exactly one member of each value union.
		for _, v := range values {
			for k := range v.(map[string]any) {
				if attribute != "" && k != attribute {
					return miInvalid("The values of one filter must name the same attribute.")
				}
				attribute = k
			}
		}
		switch filter["operator"] {
		case "EQUAL":
			if len(values) != 1 {
				return miInvalid("EQUAL takes one value.")
			}
		case "BETWEEN":
			if len(values) != 2 || (attribute != "createdAt" && attribute != "updatedAt" && attribute != "DICOMStudyDateAndTime") {
				return miInvalid("BETWEEN takes two createdAt, updatedAt or DICOMStudyDateAndTime values.")
			}
		}
	}
	return nil
}

func miSearch(q *request) (map[string]any, error) {
	datastore := q.input["datastoreId"].(string)
	if _, err := q.miDatastore(q.e.store.db, datastore); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, miModel, q.region, "imageSet", datastore)
	if err != nil {
		return nil, err
	}
	criteria, _ := q.input["searchCriteria"].(map[string]any)
	filters, _ := criteria["filters"].([]any)
	var matched []row
	for _, r := range rows {
		ok := true
		for _, f := range filters {
			if !miMatches(r.Document, f.(map[string]any)) {
				ok = false
				break
			}
		}
		if ok {
			matched = append(matched, r)
		}
	}
	sortSpec, _ := criteria["sort"].(map[string]any)
	field, order := "updatedAt", "DESC"
	if sortSpec != nil {
		field, order = sortSpec["sortField"].(string), sortSpec["sortOrder"].(string)
	}
	key := func(r row) string {
		if field == "DICOMStudyDateAndTime" {
			return dataText(r.Document["studyDate"]) + dataText(r.Document["studyTime"])
		}
		return miTime(r.Document[field]).Format(time.RFC3339Nano)
	}
	sort.SliceStable(matched, func(i, j int) bool {
		a, b := key(matched[i]), key(matched[j])
		if a == b {
			return matched[i].Seq < matched[j].Seq
		}
		return (a < b) == (order == "ASC")
	})
	var summaries []any
	for _, r := range matched {
		d := r.Document
		tags := map[string]any{"DICOMPatientId": d["patientID"], "DICOMPatientName": d["patientName"], "DICOMPatientBirthDate": d["patientBirthDate"],
			"DICOMPatientSex": d["patientSex"], "DICOMStudyInstanceUID": d["studyInstanceUID"], "DICOMStudyId": d["studyID"],
			"DICOMStudyDescription": d["studyDescription"], "DICOMAccessionNumber": d["accessionNumber"], "DICOMSeriesInstanceUID": d["seriesInstanceUID"],
			"DICOMSeriesModality": d["modality"], "DICOMSeriesBodyPart": d["bodyPart"], "DICOMStudyDate": d["studyDate"], "DICOMStudyTime": d["studyTime"]}
		if n, err := strconv.Atoi(dataText(d["seriesNumber"])); err == nil {
			tags["DICOMSeriesNumber"] = int64(n)
		}
		for k, v := range tags {
			if v == nil {
				delete(tags, k)
			}
		}
		summaries = append(summaries, map[string]any{"imageSetId": r.ID, "version": int64(atoiOr(dataText(d["versionId"]), 0)),
			"createdAt": d["createdAt"], "updatedAt": d["updatedAt"], "isPrimary": d["isPrimary"] == true, "DICOMTags": tags})
	}
	scope, _ := json.Marshal(q.input["searchCriteria"])
	page, next, err := miPage(summaries, q.input, "search:"+datastore+":"+string(scope), 50)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"imageSetsMetadataSummaries": page}
	if page == nil {
		out["imageSetsMetadataSummaries"] = []any{}
	}
	if sortSpec != nil {
		out["sort"] = sortSpec
	}
	if next != "" {
		out["nextToken"] = next
	}
	return q.miEncode(out)
}

func miTime(v any) time.Time {
	switch t := v.(type) {
	case string:
		if parsed, err := time.Parse(time.RFC3339Nano, t); err == nil {
			return parsed
		}
	case time.Time:
		return t
	}
	return time.Time{}
}

// miMatches evaluates one filter against an image set row. Each value names
// exactly one attribute, as the engine checks.
func miMatches(doc, filter map[string]any) bool {
	values := filter["values"].([]any)
	var attribute string
	var value any
	for attribute, value = range values[0].(map[string]any) {
	}
	switch attribute {
	case "isPrimary":
		return (doc["isPrimary"] == true) == (value == true)
	case "createdAt", "updatedAt":
		at := miTime(doc[attribute])
		if filter["operator"] == "EQUAL" {
			return at.Equal(miTime(value))
		}
		last := miTime(values[1].(map[string]any)[attribute])
		return !at.Before(miTime(value)) && !at.After(last)
	case "DICOMStudyDateAndTime":
		stored := dataText(doc["studyDate"]) + dataText(doc["studyTime"])
		lower := miDateTime(value)
		if filter["operator"] == "EQUAL" {
			return stored == lower || dataText(doc["studyDate"]) == lower
		}
		return stored >= lower && stored <= miDateTime(values[1].(map[string]any)[attribute])
	}
	return doc[miSearchFields[attribute]] == value
}

func miDateTime(v any) string {
	m := miMap(v)
	return dataText(m["DICOMStudyDate"]) + dataText(m["DICOMStudyTime"])
}
