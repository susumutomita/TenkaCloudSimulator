package catalog

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"time"
)

// The hand-off of an application version to the local CloudFormation. A
// template is a catalog resource that names one stored version for an hour.
// Its TemplateUrl carries the unguessable template ID under a reserved name
// that no server answers: only the CreateStack and ValidateTemplate operations
// of the local CloudFormation resolve it, through ServerlessRepoTemplate, to
// the template the version was published with.

// sarTemplateLife is the documented life of a template.
const sarTemplateLife = time.Hour

const sarNoTemplate = "This version was stored by an earlier release of the simulator without its template; publish a new version to hand it to CloudFormation."

var sarTemplateLink = regexp.MustCompile(`^https://serverlessrepo\.([a-z0-9-]+)\.simulator\.invalid/templates/([0-9a-f-]{36})$`)

func sarTemplateURL(region, id string) string {
	return "https://serverlessrepo." + region + ".simulator.invalid/templates/" + id
}

// sarTemplateAt is the Resource.At of a template: past its expiration time, or
// without a readable one, it is EXPIRED.
func sarTemplateAt(template map[string]any, now time.Time) {
	if expires, err := time.Parse(time.RFC3339Nano, dataText(template["ExpirationTime"])); err != nil || !now.Before(expires) {
		template["Status"] = "EXPIRED"
	}
}

// sarHandOff completes a template in the transaction that stores it. The local
// CloudFormation must accept the declarations of the version, so no ACTIVE
// template exists for one it cannot deploy.
func sarHandOff(q *request, tx *sql.Tx, r *row) error {
	accepts := q.e.cfg.StackTemplate
	if accepts == nil {
		return invalid("This simulator does not serve CloudFormation itself, so no CloudFormation request could read the template.")
	}
	application := dataText(r.Document["ApplicationId"])
	version, err := q.sarFind(tx, application, dataText(r.Document["SemanticVersion"]))
	if errors.Is(err, sql.ErrNoRows) {
		return q.missingResource("version", application, "This application has no version to deploy.")
	}
	if err != nil {
		return err
	}
	body, err := sarTemplateBody(q.ctx, tx, application, version.semver)
	if errors.Is(err, sql.ErrNoRows) {
		return invalid(sarNoTemplate)
	}
	if err != nil {
		return err
	}
	if err := accepts(body); err != nil {
		return invalid("The local CloudFormation cannot deploy version %s: %s", version.semver, err)
	}
	now := q.now()
	r.Document["SemanticVersion"] = version.semver
	r.Document["CreationTime"] = now.Format(time.RFC3339Nano)
	r.Document["ExpirationTime"] = now.Add(sarTemplateLife).Format(time.RFC3339Nano)
	r.Document["TemplateUrl"] = sarTemplateURL(r.Region, r.ID)
	return q.sarForgetExpired(tx, r)
}

// sarForgetExpired drops the oldest template of an application that holds as
// many as the simulator keeps, when it has expired. Every template lives
// equally long, so while the oldest one is ACTIVE they all are.
func (q *request) sarForgetExpired(tx *sql.Tx, r *row) error {
	res := q.resource()
	oldest, err := scanRow(tx.QueryRowContext(q.ctx, "SELECT "+columns+" FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=? ORDER BY seq DESC LIMIT 1 OFFSET ?",
		r.Service, r.Region, r.Kind, r.Parent, res.liveLimit()-1))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if res.advance(oldest, q.now()); oldest.Document["Status"] != "EXPIRED" {
		return nil
	}
	return deleteRow(tx, oldest)
}

// sarTemplateBody returns the template a version was published with, or
// sql.ErrNoRows when an earlier release stored the version without it.
func sarTemplateBody(ctx context.Context, db sarReader, application, semver string) (string, error) {
	var body string
	err := db.QueryRowContext(ctx, "SELECT template FROM aws_sar_versions WHERE application=? AND semver=? AND template IS NOT NULL", application, semver).Scan(&body)
	return body, err
}

// ServerlessRepoTemplate returns the template behind a TemplateUrl of the
// repository. A location of any other form, a link nobody was given and an
// expired one answer sql.ErrNoRows. The link itself is the authority to read
// that one template, so it is resolved for whoever holds it.
func ServerlessRepoTemplate(ctx context.Context, db *sql.DB, link string, now time.Time) (string, error) {
	match := sarTemplateLink.FindStringSubmatch(link)
	if match == nil {
		return "", sql.ErrNoRows
	}
	template, err := scanRow(db.QueryRowContext(ctx, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='serverlessrepo' AND region=? AND kind='template' AND id=?", match[1], match[2]))
	if err != nil {
		return "", err
	}
	if sarTemplateAt(template.Document, now); template.Document["Status"] != "ACTIVE" {
		return "", sql.ErrNoRows
	}
	return sarTemplateBody(ctx, db, dataText(template.Document["ApplicationId"]), dataText(template.Document["SemanticVersion"]))
}
