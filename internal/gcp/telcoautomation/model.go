// Package telcoautomation manages local v1 blueprint drafts and approved
// revisions. It has no deployment engine and never interprets a package file.
package telcoautomation

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	Cluster       = "lab"
	Source        = "local-example"
	maxBlueprints = 50
	maxRevisions  = 20
	draft         = "DRAFT"
	proposed      = "PROPOSED"
	approved      = "APPROVED"
	sample        = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\ndata:\n  site: training\n"
)

var Regions = []string{"us-central1", "europe-west1"}
var identifier = regexp.MustCompile("^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$")
var revision = regexp.MustCompile("^[1-9][0-9]{0,8}$")

type file struct {
	Path     string `json:"path"`
	Content  string `json:"content"`
	Editable bool   `json:"editable"`
}

type blueprint struct {
	Name         string      `json:"name"`
	Source       string      `json:"sourceBlueprint"`
	Provider     string      `json:"sourceProvider"`
	Display      string      `json:"displayName,omitempty"`
	Labels       rest.Labels `json:"labels,omitempty"`
	Files        []file      `json:"files,omitempty"`
	State        string      `json:"approvalState"`
	Revision     string      `json:"revisionId,omitempty"`
	RevisionTime string      `json:"revisionCreateTime,omitempty"`
	Created      string      `json:"createTime"`
	Updated      string      `json:"updateTime"`
}

// The editable property belongs to the library. A client cannot add files,
// change their permissions or turn a missing value into an empty file.
type input struct {
	Name    *string      `json:"name"`
	Display *string      `json:"displayName"`
	Source  *string      `json:"sourceBlueprint"`
	Labels  *rest.Labels `json:"labels"`
	Files   []struct {
		Path     string  `json:"path"`
		Content  *string `json:"content"`
		Editable *bool   `json:"editable"`
	} `json:"files"`
}

func (b *blueprint) change(q *rest.Request, create bool) error {
	var in input
	if err := q.Decode("Blueprint", "is not an editable blueprint field.", &in); err != nil {
		return err
	}
	if in.Name != nil && *in.Name != b.Name {
		return rest.Invalid("The blueprint name must match the request path.")
	}
	if create {
		if in.Source == nil || *in.Source == "" {
			return rest.Invalid("A sourceBlueprint ID is required.")
		}
		if *in.Source != Source {
			return rest.NotFound("This source blueprint is not available in the local library.")
		}
		b.Source = Source
		b.Provider = "TenkaCloud Simulator"
		b.Files = []file{{Path: "config.yaml", Content: sample, Editable: true}}
	} else {
		if b.State == proposed {
			return rest.FailedPrecondition("Reject the proposal before editing the blueprint.")
		}
		if in.Source != nil {
			return rest.Invalid("sourceBlueprint is immutable.")
		}
		// Reject a partially understood mask instead of dropping part of a change.
		seen := map[string]bool{}
		for _, field := range strings.Split(q.Query.Get("updateMask"), ",") {
			if seen[field] || !slices.Contains([]string{"files", "displayName", "labels"}, field) {
				return rest.Invalid("Specify files, displayName or labels once each in updateMask.")
			}
			seen[field] = true
		}
		if seen["files"] != (in.Files != nil) || seen["displayName"] != (in.Display != nil) || seen["labels"] != (in.Labels != nil) {
			return rest.Invalid("Supply exactly the fields in updateMask.")
		}
	}
	if in.Display != nil {
		if utf8.RuneCountInString(*in.Display) > 128 || strings.ContainsAny(*in.Display, "\x00\r\n") {
			return rest.Invalid("Use a single-line display name of at most 128 characters.")
		}
		b.Display = *in.Display
	}
	if in.Labels != nil {
		b.Labels = *in.Labels
	}
	if in.Files != nil {
		if len(in.Files) != 1 || in.Files[0].Path != "config.yaml" || in.Files[0].Content == nil || in.Files[0].Editable != nil && !*in.Files[0].Editable {
			return rest.Invalid("Supply only the editable file config.yaml with its content.")
		}
		content := *in.Files[0].Content
		if len(content) > 16<<10 || strings.ContainsRune(content, 0) {
			return rest.Invalid("File content must be text of at most 16 KiB.")
		}
		b.Files[0].Content = content
	}
	b.State, b.Revision, b.RevisionTime = draft, "", ""
	return nil
}

var equality = regexp.MustCompile(`^state\s*=\s*(DRAFT|PROPOSED|APPROVED)$`)

func states(filter string) ([]string, error) {
	if filter == "" {
		return []string{draft, proposed, approved}, nil
	}
	var allowed []string
	for part := range strings.SplitSeq(filter, " OR ") {
		match := equality.FindStringSubmatch(strings.TrimSpace(part))
		if match == nil {
			return nil, rest.Invalid("Filter by state = DRAFT, PROPOSED or APPROVED, joined with OR.")
		}
		allowed = append(allowed, match[1])
	}
	return allowed, nil
}
