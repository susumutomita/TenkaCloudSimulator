package catalog

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Stored video face searches.
const (
	rekJobLife = 7 * 24 * time.Hour // results and ClientRequestToken
	rekJobPage = 1000

	// Simulator limits, not Rekognition quotas.
	rekJobs       = 50
	rekJobMatches = 500
)

// rekJobFor returns the job that a client token already started, or "".
func (q *request) rekJobFor(db querier, token, digest string) (id string, err error) {
	if token == "" {
		return "", nil
	}
	var made string
	err = db.QueryRow("SELECT id, fingerprint FROM aws_rekognition_face_searches WHERE region=? AND token=? AND token<>'' AND created_ms>?",
		q.region, token, q.now().Add(-rekJobLife).UnixMilli()).Scan(&id, &made)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err == nil && made != digest {
		return "", &fault{kind: "mismatch", message: "ClientRequestToken was used with other request parameters."}
	}
	return id, err
}

// rekStartFaceSearch finds the declared persons of a stored video in a
// collection. The search is finished and stored before the request is answered.
func rekStartFaceSearch(q *request) (map[string]any, error) {
	if err := q.rekAuthorizeCollection(); err != nil {
		return nil, err
	}
	if _, sent := q.input["NotificationChannel"]; sent {
		return nil, &fault{kind: "unsupported", message: "NotificationChannel is not supported by the simulator: poll GetFaceSearch."}
	}
	token, digest := dataText(q.input["ClientRequestToken"]), fingerprint(q.input, "ClientRequestToken")
	id, err := q.rekJobFor(mskReader{q.ctx, q.e.store.db}, token, digest)
	if err != nil || id != "" {
		return map[string]any{"JobId": id}, err
	}
	video := q.input["Video"].(map[string]any)
	object, _ := video["S3Object"].(map[string]any)
	data, err := q.rekObject("Video", object)
	if err != nil {
		return nil, err
	}
	sum := rekHash(data)
	var media rekMedia
	var faces []row
	if err := q.comprehendSnapshot(func(tx *sql.Tx) (err error) {
		if faces, err = q.rekStored(tx); err == nil {
			media, err = rekDeclared(tx, sum)
		}
		return err
	}); err != nil {
		return nil, err
	}
	if media.Persons == nil {
		return nil, rekUndeclared("persons", "video", sum)
	}
	job := map[string]any{"JobStatus": "SUCCEEDED", "Video": video, "VideoMetadata": media.Metadata}
	if tag, sent := q.input["JobTag"]; sent {
		job["JobTag"] = tag
	}
	persons, total := []any{}, 0
	for _, person := range media.Persons {
		found := map[string]any{"Timestamp": person.Timestamp, "Person": map[string]any{"Index": person.Index,
			"BoundingBox": person.Face.Detail["BoundingBox"], "Face": person.Face.detail(nil)}}
		if matches := rekMatches(faces, person.Face.Vector, rekThreshold(q.input, "FaceMatchThreshold")); len(matches) > 0 {
			found["FaceMatches"], total = matches, total+len(matches)
		}
		if persons = append(persons, found); total > rekJobMatches {
			break
		}
	}
	if job["Persons"] = persons; total > rekJobMatches {
		delete(job, "Persons")
		job["JobStatus"], job["StatusMessage"] = "FAILED", fmt.Sprintf("The simulator stores at most %d face matches of one job; this video has more. Raise FaceMatchThreshold.", rekJobMatches)
	}
	document, err := json.Marshal(job)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if id, err = q.rekJobFor(tx, token, digest); err != nil || id != "" {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_rekognition_face_searches WHERE created_ms<=?", q.now().Add(-rekJobLife).UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_rekognition_face_searches WHERE id IN (SELECT id FROM aws_rekognition_face_searches ORDER BY created_ms DESC, rowid DESC LIMIT -1 OFFSET ?)", rekJobs-1); err != nil {
			return err
		}
		if id, err = newID("hex:64", ""); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_rekognition_face_searches VALUES(?,?,?,?,?,?)", id, q.region, token, digest, q.now().UnixMilli(), string(document)))
	})
	return map[string]any{"JobId": id}, err
}

func rekGetFaceSearch(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id, order := dataText(q.input["JobId"]), dataText(q.input["SortBy"])
	var document []byte
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT document FROM aws_rekognition_face_searches WHERE id=? AND region=? AND created_ms>?",
		id, q.region, q.now().Add(-rekJobLife).UnixMilli()).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &fault{kind: "notfound", message: "The job " + id + " does not exist, or its results are no longer kept."}
	}
	if err != nil {
		return nil, err
	}
	var job map[string]any
	if err := json.Unmarshal(document, &job); err != nil {
		return nil, err
	}
	job["JobId"] = id
	persons, _ := job["Persons"].([]any)
	first, second := "Timestamp", "Person.Index"
	if order == "INDEX" {
		first, second = second, first
	}
	slices.SortStableFunc(persons, func(a, b any) int {
		for _, path := range []string{first, second} {
			if by := cmp.Compare(lookupPath(a.(map[string]any), path).(float64), lookupPath(b.(map[string]any), path).(float64)); by != 0 {
				return by
			}
		}
		return 0
	})
	scope, start := id+"\x00"+first, int64(0)
	if token := dataText(q.input["NextToken"]); token != "" {
		var valid bool
		if start, valid = pageAfter(token, q.op.Name, q.region, scope); !valid || start >= int64(len(persons)) {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
	}
	size := int64(rekJobPage)
	if n, sent := q.input["MaxResults"].(int64); sent {
		size = min(size, n)
	}
	if persons = persons[start:]; int64(len(persons)) > size {
		persons = persons[:size]
		job["NextToken"] = pageToken(q.op.Name, q.region, scope, start+size)
	}
	if job["JobStatus"] == "SUCCEEDED" {
		job["Persons"] = persons
	}
	return q.comprehendProject(job)
}
