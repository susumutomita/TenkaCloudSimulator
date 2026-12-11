package catalog

import (
	"database/sql"
	"errors"
	"regexp"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// scPortfolio reads a portfolio row by its identifier only.
func (q *request) scPortfolio(db querier, id string) (row, error) {
	r, err := findBy(db, q.b.spec.Model, q.region, "portfolio", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return r, scNotFound("The portfolio " + id)
	}
	return r, err
}

func (q *request) scDeletePortfolio() (map[string]any, error) {
	id := scString(q.input, "Id")
	if err := q.authorize(q.scPortfolioARN(id)); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := q.scPortfolio(tx, id)
		if err != nil {
			return err
		}
		var products, principals int
		if err := tx.QueryRowContext(q.ctx, "SELECT (SELECT count(*) FROM aws_sc_portfolio_products WHERE portfolio=?),(SELECT count(*) FROM aws_sc_principals WHERE portfolio=?)", r.ARN, r.ARN).Scan(&products, &principals); err != nil {
			return err
		}
		if products > 0 || principals > 0 {
			return &fault{kind: "dependents", code: "ResourceInUseException", message: "The portfolio has associated products or principals; disassociate them first."}
		}
		return deleteRow(tx, r)
	})
}

// scPrincipalARN checks the documented PrincipalARN form of each type.
func scPrincipalARN(arn, kind string) error {
	switch kind {
	case "IAM":
		if !scIAMPrincipal.MatchString(arn) {
			return Failure("InvalidParametersException", "With PrincipalType IAM, PrincipalARN is a full IAM user, role or group ARN such as arn:aws:iam::123456789012:role/Name.")
		}
	case "IAM_PATTERN":
		if !scIAMPattern.MatchString(arn) {
			return Failure("InvalidParametersException", "With PrincipalType IAM_PATTERN, PrincipalARN is an IAM ARN without an account ID such as arn:aws:iam:::role/Name*.")
		}
	}
	return nil
}

func (q *request) scPrincipalAssociation() (map[string]any, error) {
	portfolio, arn := scString(q.input, "PortfolioId"), scString(q.input, "PrincipalARN")
	// The two documented ARN forms are disjoint, so the ARN alone names the
	// stored association; DisassociatePrincipalFromPortfolio defaults to IAM.
	kind, typed := q.input["PrincipalType"].(string)
	if !typed {
		kind = "IAM"
	}
	if err := scPrincipalARN(arn, kind); err != nil {
		return nil, err
	}
	if err := q.authorize(q.scPortfolioARN(portfolio)); err != nil {
		return nil, err
	}
	associate := q.op.Name == "AssociatePrincipalWithPortfolio"
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := q.scPortfolio(tx, portfolio)
		if err != nil {
			return err
		}
		var found bool
		if err := tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_sc_principals WHERE portfolio=? AND principal_arn=?)", r.ARN, arn).Scan(&found); err != nil {
			return err
		}
		if !associate {
			if !found {
				return scNotFound("The principal association")
			}
			return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_sc_principals WHERE portfolio=? AND principal_arn=?", r.ARN, arn))
		}
		if found {
			return nil
		}
		var total, patterns int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*),coalesce(sum(principal_type='IAM_PATTERN'),0) FROM aws_sc_principals WHERE portfolio=?", r.ARN).Scan(&total, &patterns); err != nil {
			return err
		}
		if total >= scPrincipalsPerPortfol {
			return Failure("LimitExceededException", "At most 100 users, groups and roles are associated with a portfolio.")
		}
		if kind == "IAM_PATTERN" && patterns >= scPatternsPerPortfolio {
			return Failure("LimitExceededException", "At most 10 principals of PrincipalType IAM_PATTERN are associated with a portfolio.")
		}
		_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_sc_principals(portfolio,principal_arn,principal_type) VALUES(?,?,?)", r.ARN, arn, kind)
		return err
	})
}

func (q *request) scListPrincipals() (map[string]any, error) {
	portfolio := scString(q.input, "PortfolioId")
	if err := q.authorize(q.scPortfolioARN(portfolio)); err != nil {
		return nil, err
	}
	size, after, err := q.scPage(portfolio)
	if err != nil {
		return nil, err
	}
	db := q.e.store.db
	r, err := q.scPortfolio(db, portfolio)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(q.ctx, "SELECT seq,principal_arn,principal_type FROM aws_sc_principals WHERE portfolio=? AND seq>? ORDER BY seq LIMIT ?", r.ARN, after, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, principals := map[string]any{}, []any{}
	var last int64
	for rows.Next() {
		var seq int64
		var arn, kind string
		if err := rows.Scan(&seq, &arn, &kind); err != nil {
			return nil, err
		}
		if len(principals) == size {
			q.scNextToken(out, portfolio, true, last)
			break
		}
		last = seq
		principals = append(principals, map[string]any{"PrincipalARN": arn, "PrincipalType": kind})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["Principals"] = principals
	return out, nil
}

func (q *request) scProductAssociation() (map[string]any, error) {
	if _, sent := q.input["SourcePortfolioId"]; sent {
		return nil, Failure("InvalidParametersException", "SourcePortfolioId is not supported: portfolio sharing is not implemented.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	portfolio, product := scString(q.input, "PortfolioId"), scString(q.input, "ProductId")
	associate := q.op.Name == "AssociateProductWithPortfolio"
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := q.scPortfolio(tx, portfolio)
		if err != nil {
			return err
		}
		if _, err := q.scProductByID(tx, product); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_sc_portfolio_products WHERE portfolio=? AND product=?)", r.ARN, product).Scan(&exists); err != nil {
			return err
		}
		if !associate {
			if !exists {
				return scNotFound("The product association")
			}
			return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_sc_portfolio_products WHERE portfolio=? AND product=?", r.ARN, product))
		}
		if exists {
			return nil
		}
		var n int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_sc_portfolio_products WHERE portfolio=?", r.ARN).Scan(&n); err != nil {
			return err
		}
		if n >= scProductsPerPortfolio {
			return Failure("LimitExceededException", "At most 150 products are associated with a portfolio.")
		}
		_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_sc_portfolio_products(region,portfolio,product,path_id) VALUES(?,?,?,?)", q.region, r.ARN, product, scID("lpv3-"))
		return err
	})
}

func (q *request) scListPortfoliosForProduct() (map[string]any, error) {
	product := scString(q.input, "ProductId")
	if err := q.authorize(q.scProductARN(product)); err != nil {
		return nil, err
	}
	size, after, err := q.scPage(product)
	if err != nil {
		return nil, err
	}
	db := q.e.store.db
	if _, err := q.scProductByID(db, product); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(q.ctx, "SELECT seq,portfolio FROM aws_sc_portfolio_products WHERE region=? AND product=? AND seq>? ORDER BY seq LIMIT ?", q.region, product, after, size+1)
	if err != nil {
		return nil, err
	}
	type link struct {
		seq int64
		arn string
	}
	var links []link
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.seq, &l.arn); err != nil {
			rows.Close()
			return nil, err
		}
		links = append(links, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out, details := map[string]any{}, []any{}
	res := q.b.spec.resource("portfolio")
	for i, l := range links {
		if i == size {
			q.scNextToken(out, product, true, links[i-1].seq)
			break
		}
		r, err := findARN(db, q.b.spec.Model, l.arn)
		if err != nil {
			return nil, err
		}
		details = append(details, q.responseDocument(res, r, res.Shape))
	}
	out["PortfolioDetails"] = details
	return out, nil
}

// scPath is a launch path: one portfolio that holds the product and grants
// the caller access.
type scPath struct {
	Seq      int64
	ID, Name string
}

// scCallerMatches reports whether a principal association grants the
// calling simulator identity access. A simulator identity is matched as the
// IAM user or role of its name in this account; IAM groups match nobody,
// because simulator identities have no group membership.
func (q *request) scCallerMatches(arn, kind string) bool {
	name := q.principal
	switch kind {
	case "IAM":
		prefix := "arn:aws:iam::" + q.e.cfg.Account + ":"
		return arn == prefix+"user/"+name || arn == prefix+"role/"+name
	case "IAM_PATTERN":
		pattern := scPrincipalPattern(strings.TrimPrefix(arn, "arn:aws:iam:::"))
		return pattern.MatchString("user/"+name) || pattern.MatchString("role/"+name)
	}
	return false
}

// scPrincipalPattern compiles the resource part of an IAM_PATTERN principal
// as AssociatePrincipalWithPortfolio documents it: "*" matches any run of
// characters and "?" matches zero or one character; every other character,
// brackets included, matches itself.
func scPrincipalPattern(resource string) *regexp.Regexp {
	var expression strings.Builder
	expression.WriteString("^")
	for _, r := range resource {
		switch r {
		case '*':
			expression.WriteString(".*")
		case '?':
			expression.WriteString(".?")
		default:
			expression.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	expression.WriteString("$")
	return regexp.MustCompile(expression.String())
}

// scPaths lists the caller's launch paths to a product in association order.
// The simulator administrator is not an IAM principal and, as it is granted
// every IAM action, reaches the product through every portfolio.
func (q *request) scPaths(db querier, product string) ([]scPath, error) {
	rows, err := db.Query("SELECT a.seq,a.path_id,r.name,r.arn FROM aws_sc_portfolio_products a JOIN aws_catalog_resources r ON r.arn=a.portfolio WHERE a.region=? AND a.product=? ORDER BY a.seq", q.region, product)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		path scPath
		arn  string
	}
	var all []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.path.Seq, &c.path.ID, &c.path.Name, &c.arn); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []scPath
	for _, c := range all {
		granted := q.principal == core.Administrator
		if !granted {
			principals, err := db.Query("SELECT principal_arn,principal_type FROM aws_sc_principals WHERE portfolio=?", c.arn)
			if err != nil {
				return nil, err
			}
			for principals.Next() {
				var arn, kind string
				if err := principals.Scan(&arn, &kind); err != nil {
					principals.Close()
					return nil, err
				}
				granted = granted || q.scCallerMatches(arn, kind)
			}
			principals.Close()
			if err := principals.Err(); err != nil {
				return nil, err
			}
		}
		if granted {
			out = append(out, c.path)
		}
	}
	return out, nil
}

func (q *request) scListLaunchPaths() (map[string]any, error) {
	product := scString(q.input, "ProductId")
	if err := q.authorize(q.scProductARN(product)); err != nil {
		return nil, err
	}
	size, after, err := q.scPage(product)
	if err != nil {
		return nil, err
	}
	db := q.e.store.db
	if _, err := q.scProductByID(db, product); err != nil {
		return nil, err
	}
	paths, err := q.scPaths(db, product)
	if err != nil {
		return nil, err
	}
	out, summaries := map[string]any{}, []any{}
	var last int64
	for _, p := range paths {
		if p.Seq <= after {
			continue
		}
		if len(summaries) == size {
			q.scNextToken(out, product, true, last)
			break
		}
		last = p.Seq
		summaries = append(summaries, map[string]any{"Id": p.ID, "Name": p.Name, "ConstraintSummaries": []any{}, "Tags": []any{}})
	}
	out["LaunchPathSummaries"] = summaries
	return out, nil
}
