package codecatalyst

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"strings"
)

const maxProjects = 100

func createProject(tx *sql.Tx, space, display, description string) (Project, error) {
	p := Project{space, projectName(display), display, description}
	var count int
	var exists bool
	err := tx.QueryRow("SELECT count(*),count(CASE WHEN name=? THEN 1 END) FROM aws_cc_projects WHERE space=?", p.Name, space).Scan(&count, &exists)
	if err != nil {
		return p, err
	}
	if exists {
		return p, conflict("A project with this name already exists in this space.")
	}
	if count >= maxProjects {
		return p, Fault{402, "ServiceQuotaExceededException", "A space can have at most 100 projects."}
	}
	_, err = tx.Exec("INSERT INTO aws_cc_projects(space,name,display,description,cursor) VALUES(?,?,?,?,?)", space, p.Name, display, description, rand.Text())
	return p, err
}

func (in Input) project(tx *sql.Tx, op string) (any, error) {
	switch op {
	case "CreateProject":
		description := ""
		if in.Description != nil {
			description = *in.Description
		}
		return createProject(tx, in.Space, in.Display, description)
	case "ListProjects":
		return page(tx, in, "SELECT cursor,name,display,description FROM aws_cc_projects WHERE space=? ORDER BY name", scanProject, in.Space)
	}
	p := Project{Space: in.Space, Name: in.Project}
	err := tx.QueryRow("SELECT display,description FROM aws_cc_projects WHERE space=? AND name=?", p.Space, p.Name).Scan(&p.Display, &p.Description)
	if err != nil {
		return nil, err
	}
	switch op {
	case "GetProject":
		return p, nil
	case "UpdateProject":
		p.Description = *in.Description
		_, err = tx.Exec("UPDATE aws_cc_projects SET description=? WHERE space=? AND name=?", p.Description, p.Space, p.Name)
		return p, err
	case "DeleteProject":
		_, err = tx.Exec("DELETE FROM aws_cc_projects WHERE space=? AND name=?", p.Space, p.Name)
		return map[string]string{"spaceName": p.Space, "name": p.Name, "displayName": p.Display}, err
	case "ListWorkflows":
		return page(tx, in, "SELECT cursor,data FROM aws_cc_workflows WHERE space=? AND project=? ORDER BY id", scanWorkflow, p.Space, p.Name)
	case "GetWorkflow":
		var data string
		err = tx.QueryRow("SELECT data FROM aws_cc_workflows WHERE space=? AND project=? AND id=?", p.Space, p.Name, strings.ToLower(in.ID)).Scan(&data)
		if err != nil {
			return nil, err
		}
		var w workflow
		if err = json.Unmarshal([]byte(data), &w); err != nil {
			return nil, err
		}
		w.Space, w.Project = p.Space, p.Name
		return w, nil
	}
	return nil, Invalid("Unknown project operation.")
}

func scanProject(rows *sql.Rows, c *string, p *Project) error {
	return rows.Scan(c, &p.Name, &p.Display, &p.Description)
}
func scanWorkflow(rows *sql.Rows, c *string, w *workflow) error {
	var data []byte
	if err := rows.Scan(c, &data); err != nil {
		return err
	}
	return json.Unmarshal(data, w)
}
