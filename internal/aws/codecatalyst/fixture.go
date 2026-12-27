package codecatalyst

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"time"
	"unicode"
)

type Fixture struct {
	Spaces []fixtureSpace `json:"spaces"`
}
type fixtureSpace struct {
	Space
	Projects []fixtureProject `json:"projects"`
}
type fixtureProject struct {
	Display     string           `json:"displayName"`
	Description string           `json:"description"`
	Workflows   []workflowSource `json:"workflows"`
}

type workflowSource struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Repository string `json:"sourceRepositoryName"`
	Branch     string `json:"sourceBranchName"`
	Definition struct {
		Path string `json:"path"`
	} `json:"definition"`
	Mode   string `json:"runMode"`
	Status string `json:"status"`
}

type workflow struct {
	workflowSource
	Space   string    `json:"spaceName,omitempty"`
	Project string    `json:"projectName,omitempty"`
	Created time.Time `json:"createdTime"`
	Updated time.Time `json:"lastUpdatedTime"`
}

var repository = regexp.MustCompile(`^[\w.-]{1,100}$`)

func textField(s string, limit int) bool {
	return s != "" && len(s) <= limit && strings.TrimSpace(s) == s && !strings.ContainsFunc(s, unicode.IsControl)
}

func (w workflowSource) valid() bool {
	path := w.Definition.Path
	return uuidPattern.MatchString(w.ID) && textField(w.Name, 100) &&
		repository.MatchString(w.Repository) && !strings.HasSuffix(w.Repository, ".git") && w.Repository != "." && w.Repository != ".." &&
		textField(w.Branch, 100) && textField(path, 256) && fs.ValidPath(path) &&
		!strings.Contains(path, "\\") && strings.HasPrefix(path, ".codecatalyst/workflows/") &&
		(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml")) &&
		(w.Mode == "QUEUED" || w.Mode == "PARALLEL" || w.Mode == "SUPERSEDED") && (w.Status == "ACTIVE" || w.Status == "INVALID")
}

// The receipt outlives every imported row. An unchanged fixture never restores
// deleted projects, and a changed fixture cannot replace a team's current work.
func (f *Fixture) importOnce(tx *sql.Tx) error {
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	var receipt []byte
	err = tx.QueryRow("SELECT digest FROM aws_cc_import WHERE singleton=1").Scan(&receipt)
	if err == nil {
		if !bytes.Equal(receipt, sum[:]) {
			return errors.New("CodeCatalyst fixture differs from the database's original import")
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if len(f.Spaces) < 1 || len(f.Spaces) > 100 {
		return errors.New("CodeCatalyst fixture requires 1 to 100 spaces")
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	for i, s := range f.Spaces {
		if !validName(s.Name) || !validDisplay(s.Display) || !validDescription(s.Description) || (s.Region != "us-west-2" && s.Region != "eu-west-1") || len(s.Projects) > maxProjects {
			return fmt.Errorf("invalid CodeCatalyst space at index %d", i)
		}
		_, err = tx.Exec("INSERT INTO aws_cc_spaces(name,region,display,description,cursor) VALUES(?,?,?,?,?)", s.Name, s.Region, s.Display, s.Description, rand.Text())
		if err != nil {
			return fmt.Errorf("import CodeCatalyst space %d: %w", i, err)
		}
		for j, p := range s.Projects {
			if !validDisplay(p.Display) || !validDescription(p.Description) || len(p.Workflows) > 100 {
				return fmt.Errorf("invalid CodeCatalyst project at index %d/%d", i, j)
			}
			project, err := createProject(tx, s.Name, p.Display, p.Description)
			if err != nil {
				return fmt.Errorf("import CodeCatalyst project %d/%d: %w", i, j, err)
			}
			for k, w := range p.Workflows {
				if !w.valid() {
					return fmt.Errorf("invalid CodeCatalyst workflow at index %d/%d/%d", i, j, k)
				}
				w.ID = strings.ToLower(w.ID)
				record, err := json.Marshal(workflow{workflowSource: w, Created: now, Updated: now})
				if err != nil {
					return err
				}
				_, err = tx.Exec("INSERT INTO aws_cc_workflows(space,project,id,data,cursor) VALUES(?,?,?,?,?)", s.Name, project.Name, w.ID, string(record), rand.Text())
				if err != nil {
					return fmt.Errorf("import CodeCatalyst workflow %d/%d/%d: %w", i, j, k, err)
				}
			}
		}
	}
	_, err = tx.Exec("INSERT INTO aws_cc_import(singleton,digest) VALUES(1,?)", sum[:])
	return err
}
