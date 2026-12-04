package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

type waMilestone struct {
	Number         int64
	Name, Recorded string
	View           waView
}

func (s waMilestone) output() map[string]any {
	return map[string]any{"MilestoneNumber": s.Number, "MilestoneName": s.Name, "RecordedAt": s.Recorded, "Workload": s.View.Workload, "WorkloadSummary": s.View.Workload}
}
func waLoadMilestone(s scanner) (waMilestone, error) {
	var m waMilestone
	var raw string
	err := s.Scan(&m.Number, &m.Name, &m.Recorded, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return m, waMissing("That workload milestone does not exist.")
	}
	if err != nil {
		return m, err
	}
	err = json.Unmarshal([]byte(raw), &m.View)
	return m, err
}
func (q *request) waWork(tx *sql.Tx, arn string) (map[string]any, error) {
	w, err := findARN(tx, "wellarchitected", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, waMissing("The workload does not exist in this region.")
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{"WorkloadId": w.ID}
	switch q.op.Name {
	case "AssociateLenses", "DisassociateLenses":
		aliases := waArray(q.input["LensAliases"])
		if len(aliases) == 0 {
			return nil, invalid("Select at least one custom lens ARN.")
		}
		return map[string]any{}, q.waAttach(tx, w, aliases, q.op.Name == "DisassociateLenses")
	case "ListMilestones":
		// Scan only snapshot workload metadata for the bounded listing.
		rows, err := tx.QueryContext(q.ctx, `SELECT number,name,recorded,json_extract(snapshot,'$.Workload') FROM aws_wa_milestones WHERE workload=? ORDER BY number`, arn)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		items := []any{}
		for rows.Next() {
			var n int64
			var name, at, raw string
			var doc map[string]any
			if err := rows.Scan(&n, &name, &at, &raw); err != nil {
				return nil, err
			}
			if err := json.Unmarshal([]byte(raw), &doc); err != nil {
				return nil, err
			}
			items = append(items, map[string]any{"MilestoneNumber": n, "MilestoneName": name, "RecordedAt": at, "WorkloadSummary": doc})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, q.waPage(items, "MilestoneSummaries", out)
	}
	var view waView
	if n, ok := q.input["MilestoneNumber"].(int64); ok {
		m, err := waLoadMilestone(tx.QueryRowContext(q.ctx, "SELECT number,name,recorded,snapshot FROM aws_wa_milestones WHERE workload=? AND number=?", arn, n))
		if err != nil {
			return nil, err
		}
		if q.op.Name == "GetMilestone" {
			out["Milestone"] = m.output()
			return out, nil
		}
		view = m.View
		out["MilestoneNumber"] = n
	} else {
		view, err = q.waView(tx, w)
		if err != nil {
			return nil, err
		}
	}
	switch q.op.Name {
	case "CreateMilestone":
		if len(view.Reviews) == 0 {
			return nil, waConflict("Attach a locally published custom lens before recording a review milestone.")
		}
		name := gitString(q.input["MilestoneName"])
		var n, dup int64
		if err := tx.QueryRowContext(q.ctx, "SELECT COALESCE(max(number),0),COUNT(CASE WHEN name=? THEN 1 END) FROM aws_wa_milestones WHERE workload=?", name, arn).Scan(&n, &dup); err != nil {
			return nil, err
		}
		if dup != 0 {
			return nil, waConflict("This workload already has a milestone with that name.")
		}
		if n >= 100 {
			return nil, waLimit("A workload may have at most 100 milestones.")
		}
		data, err := json.Marshal(view)
		if err != nil {
			return nil, err
		}
		if len(data) > 512<<10 {
			return nil, waLimit("One immutable workload milestone may use at most 512 KiB.")
		}
		n++
		recorded := q.now().Format(time.RFC3339Nano)
		q.waWrites.expect("EXISTS(SELECT 1 FROM aws_wa_milestones WHERE workload=? AND number=? AND name=? AND recorded=? AND snapshot=?)", arn, n, name, recorded, string(data))
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_wa_milestones VALUES(?,?,?,?,?)", arn, n, name, recorded, string(data))); err != nil {
			return nil, err
		}
		out["MilestoneNumber"] = n
		return out, nil
	case "ListLensReviews":
		items := []any{}
		for _, r := range view.Reviews {
			m, err := r.totals()
			if err != nil {
				return nil, err
			}
			items = append(items, m)
		}
		return out, q.waPage(items, "LensReviewSummaries", out)
	}
	r, err := view.review(gitString(q.input["LensAlias"]))
	if err != nil {
		return nil, err
	}
	if q.op.Name == "GetLensReview" {
		out["LensReview"], err = r.totals()
		return out, err
	}
	out["LensAlias"], out["LensArn"] = r.ARN, r.ARN
	if q.op.Name == "ListAnswers" {
		if _, ok := q.input["QuestionPriority"]; ok {
			return nil, invalid("Profile-based question priority is unavailable for local custom lenses.")
		}
		items := []any{}
		filter := gitString(q.input["PillarId"])
		for _, p := range r.Lens.Pillars {
			if filter != "" && p.ID != filter {
				continue
			}
			for _, question := range p.Questions {
				ans, err := r.answer(p, question)
				if err != nil {
					return nil, err
				}
				items = append(items, ans)
			}
		}
		return out, q.waPage(items, "AnswerSummaries", out)
	}
	p, question, err := r.question(gitString(q.input["QuestionId"]))
	if err != nil {
		return nil, err
	}
	if q.op.Name == "UpdateAnswer" {
		if err := q.waAnswerUpdate(tx, w, r, *question); err != nil {
			return nil, err
		}
	}
	out["Answer"], err = r.answer(*p, *question)
	return out, err
}
