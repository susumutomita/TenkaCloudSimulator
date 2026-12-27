// Package codecatalyst owns the team's existing spaces, projects and imported
// workflow metadata. All three are local to the same SQLite database.
package codecatalyst

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
)

const Service = "codecatalyst"

type Fault struct {
	Status        int
	Code, Message string
}

func (f Fault) Error() string      { return f.Message }
func Invalid(message string) error { return Fault{400, "ValidationException", message} }
func missing() error {
	return Fault{404, "ResourceNotFoundException", "The requested CodeCatalyst resource does not exist."}
}
func conflict(message string) error { return Fault{409, "ConflictException", message} }

const schema = `
CREATE TABLE IF NOT EXISTS aws_cc_import (singleton INTEGER PRIMARY KEY CHECK(singleton=1), digest BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS aws_cc_spaces (
 name TEXT PRIMARY KEY, region TEXT NOT NULL, display TEXT NOT NULL, description TEXT NOT NULL, cursor TEXT UNIQUE NOT NULL
);
CREATE TABLE IF NOT EXISTS aws_cc_projects (
 space TEXT NOT NULL REFERENCES aws_cc_spaces(name) ON DELETE RESTRICT, name TEXT NOT NULL,
 display TEXT NOT NULL, description TEXT NOT NULL, cursor TEXT UNIQUE NOT NULL, PRIMARY KEY(space,name)
);
CREATE TABLE IF NOT EXISTS aws_cc_workflows (
 space TEXT NOT NULL, project TEXT NOT NULL, id TEXT NOT NULL, data TEXT NOT NULL, cursor TEXT UNIQUE NOT NULL,
 PRIMARY KEY(space,project,id), FOREIGN KEY(space,project) REFERENCES aws_cc_projects(space,name) ON DELETE CASCADE
);`

type Store struct{ db *sql.DB }

func New(db *sql.DB, fixture *Fixture) (*Store, error) {
	if db == nil {
		return nil, errors.New("CodeCatalyst requires a team database")
	}
	s := &Store{db: db}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(schema); err != nil {
		return nil, err
	}
	if fixture != nil {
		if err = fixture.importOnce(tx); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return s, nil
}

type Space struct {
	Name        string `json:"name"`
	Region      string `json:"regionName,omitempty"`
	Display     string `json:"displayName"`
	Description string `json:"description"`
}

type Project struct {
	Space       string `json:"spaceName,omitempty"`
	Name        string `json:"name"`
	Display     string `json:"displayName"`
	Description string `json:"description"`
}

var (
	namePattern        = regexp.MustCompile(`^[a-zA-Z0-9]+([-_.][a-zA-Z0-9]+)*$`)
	displayPattern     = regexp.MustCompile(`^[a-zA-Z0-9]+([-_. ][a-zA-Z0-9]+)*$`)
	descriptionPattern = regexp.MustCompile(`^[a-zA-Z0-9][-a-zA-Z0-9_.,;:/+=?&$% ]*$`)
	uuidPattern        = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func validName(v string) bool    { return len(v) >= 3 && len(v) <= 63 && namePattern.MatchString(v) }
func validDisplay(v string) bool { return len(v) >= 3 && len(v) <= 63 && displayPattern.MatchString(v) }
func validDescription(v string) bool {
	return v == "" || len(v) <= 200 && descriptionPattern.MatchString(v)
}

// Input combines the route labels and the operation's permitted request members.
type Input struct {
	Space, Project, ID string  `json:"-"`
	Display            string  `json:"displayName"`
	Description        *string `json:"description"`
	MaxResults         *int    `json:"maxResults"`
	NextToken          *string `json:"nextToken"`
}

func (in Input) validate(op string) error {
	if op != "ListSpaces" && !validName(in.Space) {
		return Invalid("Provide a valid space name.")
	}
	switch op {
	case "GetProject", "UpdateProject", "DeleteProject", "ListWorkflows", "GetWorkflow":
		if !validName(in.Project) {
			return Invalid("Provide a valid project name.")
		}
	}
	if op == "GetWorkflow" && !uuidPattern.MatchString(in.ID) {
		return Invalid("Provide a workflow UUID.")
	}
	if op == "CreateProject" && !validDisplay(in.Display) {
		return Invalid("Provide a project displayName of 3 to 63 characters.")
	}
	if (op == "UpdateProject" || op == "UpdateSpace") && in.Description == nil {
		return Invalid("Provide a description to update.")
	}
	if in.Description != nil && !validDescription(*in.Description) {
		return Invalid("Provide a valid description of at most 200 characters.")
	}
	if in.MaxResults != nil && (*in.MaxResults < 1 || *in.MaxResults > 100) {
		return Invalid("maxResults must be from 1 to 100.")
	}
	if in.NextToken != nil && *in.NextToken == "" {
		return Invalid("Provide a nonempty nextToken.")
	}
	return nil
}

// Execute keeps ownership checks, quota checks and changes in one transaction.
func (s *Store) Execute(ctx context.Context, op string, in Input) (any, error) {
	if err := in.validate(op); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := in.apply(tx, op)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing()
	}
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

func (in Input) apply(tx *sql.Tx, op string) (any, error) {
	if op == "ListSpaces" {
		return page(tx, in, "SELECT cursor,name,region,display,description FROM aws_cc_spaces ORDER BY name", scanSpace)
	}
	s := Space{Name: in.Space}
	err := tx.QueryRow("SELECT region,display,description FROM aws_cc_spaces WHERE name=?", in.Space).Scan(&s.Region, &s.Display, &s.Description)
	if err != nil {
		return nil, err
	}
	switch op {
	case "GetSpace":
		return s, nil
	case "UpdateSpace":
		s.Region, s.Description = "", *in.Description
		_, err = tx.Exec("UPDATE aws_cc_spaces SET description=? WHERE name=?", s.Description, s.Name)
		return s, err
	case "DeleteSpace":
		var exists bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_cc_projects WHERE space=?)", s.Name).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, conflict("Delete the projects before deleting this space.")
		}
		_, err = tx.Exec("DELETE FROM aws_cc_spaces WHERE name=?", s.Name)
		return map[string]string{"name": s.Name, "displayName": s.Display}, err
	default:
		return in.project(tx, op)
	}
}

// Each cursor belongs to one row, and is valid only in that parent's ordered
// result set. Recreating a project with the same name gives it a new cursor.
func page[T any](tx *sql.Tx, in Input, query string, scan func(*sql.Rows, *string, *T) error, args ...any) (any, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	limit := 25
	if in.MaxResults != nil {
		limit = *in.MaxResults
	}
	items := make([]T, 0, limit)
	pending := in.NextToken
	last := ""
	for rows.Next() {
		var v T
		var cursor string
		if err = scan(rows, &cursor, &v); err != nil {
			return nil, err
		}
		if pending != nil {
			if cursor == *pending {
				pending = nil
			}
			continue
		}
		if len(items) == limit {
			return map[string]any{"items": items, "nextToken": last}, nil
		}
		items = append(items, v)
		last = cursor
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if pending != nil {
		return nil, Invalid("nextToken does not belong to this list.")
	}
	return map[string]any{"items": items}, nil
}

func scanSpace(rows *sql.Rows, c *string, s *Space) error {
	return rows.Scan(c, &s.Name, &s.Region, &s.Display, &s.Description)
}

func projectName(display string) string {
	return strings.ReplaceAll(strings.ToLower(display), " ", "-")
}
