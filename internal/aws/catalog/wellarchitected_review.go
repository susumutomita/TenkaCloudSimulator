package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

type waState struct {
	Selected   []string
	Notes      string
	Applicable bool
	Reason     string
}
type waReview struct {
	ARN, Version, Updated string
	Lens                  waLens
	Answers               map[string]waState
}
type waView struct {
	Workload map[string]any
	Reviews  []waReview
}
type waCounts map[string]int

func waMissing(s string) error  { return Failure("ResourceNotFoundException", s) }
func waConflict(s string) error { return Failure("ConflictException", s) }
func waLimit(s string) error    { return &fault{kind: "limit", message: s} }
func waStatus(s string) string {
	if s == "" {
		return "DRAFT"
	}
	return "PUBLISHED"
}
func waArray(v any) []string {
	items, _ := v.([]any)
	a := make([]string, 0, len(items))
	for _, item := range items {
		a = append(a, gitString(item))
	}
	return a
}
func waStringList(a []string) []any {
	items := make([]any, 0, len(a))
	for _, v := range a {
		items = append(items, v)
	}
	return items
}
func (r *waReview) question(id string) (*waPillar, *waQuestion, error) {
	for i := range r.Lens.Pillars {
		p := &r.Lens.Pillars[i]
		for j := range p.Questions {
			if p.Questions[j].ID == id {
				return p, &p.Questions[j], nil
			}
		}
	}
	return nil, nil, waMissing("This question is not in the attached custom lens.")
}
func (r *waReview) state(id string) waState {
	s, ok := r.Answers[id]
	if !ok {
		return waState{Applicable: true}
	}
	return s
}
func waQuestionRisk(q waQuestion, s waState) (string, error) {
	if !s.Applicable {
		return "NOT_APPLICABLE", nil
	}
	if len(s.Selected) == 0 {
		return "UNANSWERED", nil
	}
	choices, selected := map[string]bool{}, map[string]bool{}
	for _, c := range q.Choices {
		choices[c.ID] = true
	}
	for _, v := range s.Selected {
		selected[v] = true
	}
	for _, rule := range q.Rules {
		match := rule.Condition == "default"
		if !match {
			var err error
			match, err = waCondition(rule.Condition, choices, selected)
			if err != nil {
				return "", err
			}
		}
		if match {
			return waRisk[rule.Risk], nil
		}
	}
	return "", errors.New("stored custom lens has no default risk rule")
}
func (r *waReview) answer(p waPillar, q waQuestion) (map[string]any, error) {
	s := r.state(q.ID)
	risk, err := waQuestionRisk(q, s)
	if err != nil {
		return nil, err
	}
	choices := []any{}
	for _, c := range q.Choices {
		item := map[string]any{"ChoiceId": c.ID, "Title": c.Title}
		if c.Plan != nil {
			item["ImprovementPlan"] = map[string]any{"DisplayText": c.Plan.Text}
		}
		choices = append(choices, item)
	}
	a := map[string]any{"QuestionId": q.ID, "PillarId": p.ID, "QuestionTitle": q.Title, "QuestionDescription": q.Description, "Choices": choices, "SelectedChoices": waStringList(s.Selected), "IsApplicable": s.Applicable, "Risk": risk}
	if s.Notes != "" {
		a["Notes"] = s.Notes
	}
	if s.Reason != "" {
		a["Reason"] = s.Reason
	}
	return a, nil
}
func (r *waReview) totals() (map[string]any, error) {
	totals := waCounts{}
	pillars := []any{}
	for _, p := range r.Lens.Pillars {
		counts := waCounts{}
		for _, q := range p.Questions {
			risk, err := waQuestionRisk(q, r.state(q.ID))
			if err != nil {
				return nil, err
			}
			counts[risk]++
			totals[risk]++
		}
		pillars = append(pillars, map[string]any{"PillarId": p.ID, "PillarName": p.Name, "RiskCounts": counts})
	}
	return map[string]any{"LensAlias": r.ARN, "LensArn": r.ARN, "LensVersion": r.Version, "LensName": r.Lens.Name, "LensStatus": "CURRENT", "UpdatedAt": r.Updated, "RiskCounts": totals, "PillarReviewSummaries": pillars}, nil
}
func (v *waView) review(arn string) (*waReview, error) {
	for i := range v.Reviews {
		if v.Reviews[i].ARN == arn {
			return &v.Reviews[i], nil
		}
	}
	return nil, waMissing("No imported published lens with that ARN is attached to this workload at the selected time.")
}
func (q *request) waView(tx *sql.Tx, w row) (waView, error) {
	v := waView{Workload: q.responseDocument(q.resource(), w, "Workload"), Reviews: []waReview{}}
	rows, err := tx.QueryContext(q.ctx, `SELECT r.lens,l.version,l.spec,r.answers,r.updated FROM aws_wa_reviews r JOIN aws_wa_lenses l ON l.arn=r.lens WHERE r.workload=? ORDER BY r.lens`, w.ARN)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var r waReview
		var spec, ans string
		if err = rows.Scan(&r.ARN, &r.Version, &spec, &ans, &r.Updated); err != nil {
			return v, err
		}
		if err = json.Unmarshal([]byte(spec), &r.Lens); err != nil {
			return v, err
		}
		if err = json.Unmarshal([]byte(ans), &r.Answers); err != nil || r.Answers == nil {
			if err == nil {
				err = errors.New("invalid stored answers")
			}
			return v, err
		}
		v.Reviews = append(v.Reviews, r)
	}
	return v, rows.Err()
}
func (q *request) waRefresh(tx *sql.Tx, w *row) error {
	v, err := q.waView(tx, *w)
	if err != nil {
		return err
	}
	aliases := waArray(w.Document["Lenses"])
	if len(aliases) > 0 && len(aliases) == len(v.Reviews) {
		counts := map[string]any{}
		for _, r := range v.Reviews {
			review, err := r.totals()
			if err != nil {
				return err
			}
			for risk, n := range review["RiskCounts"].(waCounts) {
				a, _ := counts[risk].(int)
				counts[risk] = a + n
			}
		}
		w.Document["RiskCounts"] = counts
	} else {
		delete(w.Document, "RiskCounts")
	}
	w.Document["UpdatedAt"] = q.now().Format(time.RFC3339Nano)
	if err := q.waWrites.workload(*w, w.Generation+1); err != nil {
		return err
	}
	return updateRow(tx, *w)
}
func (q *request) waAttach(tx *sql.Tx, w row, arns []string, detach bool) error {
	aliases := waArray(w.Document["Lenses"])
	seen := map[string]bool{}
	for _, arn := range arns {
		if seen[arn] {
			return invalid("Do not repeat a custom lens ARN.")
		}
		seen[arn] = true
		if !q.waOwnLens(arn) {
			return waMissing("Specify an owned custom lens ARN in this region.")
		}
		if detach {
			if !slices.Contains(aliases, arn) {
				return waMissing("The custom lens is not attached.")
			}
			if err := q.waDetachReview(tx, w.ARN, arn); err != nil {
				return err
			}
			aliases = slices.DeleteFunc(aliases, func(s string) bool { return s == arn })
		} else {
			var version string
			err := tx.QueryRowContext(q.ctx, "SELECT version FROM aws_wa_lenses WHERE arn=?", arn).Scan(&version)
			if errors.Is(err, sql.ErrNoRows) {
				return waMissing("The custom lens was not imported in this team and region.")
			}
			if err != nil {
				return err
			}
			if version == "" {
				return waConflict("Publish the custom lens before attaching it.")
			}
			if err := q.waRestoreReview(tx, w.ARN, arn); err != nil {
				return err
			}
			if !slices.Contains(aliases, arn) {
				aliases = append(aliases, arn)
			}
		}
	}
	if len(aliases) > 20 {
		return waLimit("At most 20 lenses can be attached to one workload.")
	}
	w.Document["Lenses"] = waStringList(aliases)
	return q.waRefresh(tx, &w)
}

// Detached reviews are stored separately so active review and risk reads need
// no special cases, and a detached review cannot prevent lens deletion.
func (q *request) waDetachReview(tx *sql.Tx, workload, lens string) error {
	var answers, updated string
	if err := tx.QueryRowContext(q.ctx, "SELECT answers,updated FROM aws_wa_reviews WHERE workload=? AND lens=?", workload, lens).Scan(&answers, &updated); err != nil {
		return err
	}
	q.waWrites.expect("EXISTS(SELECT 1 FROM aws_wa_detached_reviews WHERE workload=? AND lens=? AND answers=? AND updated=?)", workload, lens, answers, updated)
	if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_wa_detached_reviews(workload,lens,answers,updated) VALUES(?,?,?,?)", workload, lens, answers, updated)); err != nil {
		return err
	}
	q.waWrites.expect("NOT EXISTS(SELECT 1 FROM aws_wa_reviews WHERE workload=? AND lens=?)", workload, lens)
	return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_wa_reviews WHERE workload=? AND lens=?", workload, lens))
}

func (q *request) waRestoreReview(tx *sql.Tx, workload, lens string) error {
	var answers, updated string
	err := tx.QueryRowContext(q.ctx, "SELECT answers,updated FROM aws_wa_detached_reviews WHERE workload=? AND lens=?", workload, lens).Scan(&answers, &updated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		answers, updated = "{}", q.now().Format(time.RFC3339Nano)
	case err != nil:
		return err
	default:
		if err := exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_wa_detached_reviews WHERE workload=? AND lens=?", workload, lens)); err != nil {
			return err
		}
	}
	q.waWrites.expect("NOT EXISTS(SELECT 1 FROM aws_wa_detached_reviews WHERE workload=? AND lens=?)", workload, lens)
	q.waWrites.review(workload, lens, answers, updated)
	return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_wa_reviews(workload,lens,answers,updated) VALUES(?,?,?,?)", workload, lens, answers, updated))
}

func (q *request) waCreated(tx *sql.Tx, w row) error {
	var customs []string
	for _, v := range waArray(w.Document["Lenses"]) {
		if !strings.HasPrefix(v, "arn:") {
			continue // Existing workload aliases have no local question definition.
		}
		official := "arn:aws:wellarchitected:" + q.region + "::lens/"
		if alias, ok := strings.CutPrefix(v, official); ok && waPublicAlias.MatchString(alias) {
			continue
		}
		if !q.waOwnLens(v) {
			return waMissing("Use a regional Well-Architected lens ARN owned by this account, or an official lens alias.")
		}
		customs = append(customs, v)
	}
	if len(customs) == 0 {
		return q.waWrites.workload(w, 1)
	}
	w.Generation = 1
	if err := q.waAttach(tx, w, customs, false); err != nil {
		return err
	}
	return q.waBudget(tx)
}
func (q *request) waAnswerUpdate(tx *sql.Tx, w row, r *waReview, question waQuestion) error {
	if q.input["ChoiceUpdates"] != nil {
		return invalid("This local review supports SelectedChoices; ChoiceUpdates are unavailable.")
	}
	s := r.state(question.ID)
	if v, ok := q.input["SelectedChoices"]; ok {
		s.Selected = waArray(v)
		valid := map[string]bool{}
		for _, c := range question.Choices {
			valid[c.ID] = true
		}
		seen := map[string]bool{}
		for _, id := range s.Selected {
			if !valid[id] || seen[id] || strings.HasSuffix(id, "_no") && len(s.Selected) != 1 {
				return invalid("Select distinct choices from this question; a none-of-these choice must be selected alone.")
			}
			seen[id] = true
		}
	}
	if v, ok := q.input["Notes"].(string); ok {
		s.Notes = v
	}
	if v, ok := q.input["IsApplicable"].(bool); ok {
		s.Applicable = v
		if v {
			s.Reason = ""
		} else if q.input["SelectedChoices"] == nil {
			s.Selected = nil
		}
	}
	if v, ok := q.input["Reason"].(string); ok {
		s.Reason = v
	}
	if !s.Applicable && len(s.Selected) > 0 || s.Applicable && s.Reason != "" && s.Reason != "NONE" {
		return invalid("A reason for non-applicability requires an inapplicable question without selected choices.")
	}
	r.Answers[question.ID] = s
	raw, err := json.Marshal(r.Answers)
	if err != nil {
		return err
	}
	if len(raw) > 64<<10 {
		return waLimit("Answers for one local lens review may use up to 64 KiB.")
	}
	r.Updated = q.now().Format(time.RFC3339Nano)
	q.waWrites.review(w.ARN, r.ARN, string(raw), r.Updated)
	if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_wa_reviews SET answers=?,updated=? WHERE workload=? AND lens=?", string(raw), r.Updated, w.ARN, r.ARN)); err != nil {
		return err
	}
	return q.waRefresh(tx, &w)
}
