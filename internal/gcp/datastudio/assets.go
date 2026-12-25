// Package datastudio serves the Data Studio API v1 over synthetic assets. The
// API has no method that creates an asset, so assets come only from a file that
// the operator names at start-up. Google publishes no discovery document or
// client library of this API; the contract is its public reference:
// https://developers.google.com/data-studio/integrate/api/reference
package datastudio

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

const (
	// Local bounds of the file and of the assets that it leaves in the database.
	fileLimit      = 1 << 20
	maxAssets      = 1000
	maxMembers     = 100
	maxTitle       = 1000
	maxDescription = 10000
	maxPlace       = 1000
)

// AssetsFile is the operator's file: the Data Studio user as whom the owner of
// the configured project calls the API, and synthetic assets.
type AssetsFile struct {
	User   string      `json:"user"`
	Assets []fileAsset `json:"assets"`
}

type fileAsset struct {
	Asset
	Permissions map[string]memberSet `json:"permissions"`
}

// Asset is the documented Asset message.
type Asset struct {
	Name             string `json:"name"`
	AssetType        string `json:"assetType"`
	Title            string `json:"title"`
	Description      string `json:"description,omitempty"`
	Owner            string `json:"owner"`
	Creator          string `json:"creator"`
	Folder           string `json:"folder,omitempty"`
	Workspace        string `json:"workspace,omitempty"`
	Trashed          bool   `json:"trashed"`
	CreateTime       string `json:"createTime"`
	UpdateTime       string `json:"updateTime"`
	UpdateByMeTime   string `json:"updateByMeTime,omitempty"`
	LastViewByMeTime string `json:"lastViewByMeTime,omitempty"`
	LastAccessTime   string `json:"lastAccessTime,omitempty"`
}

type memberSet struct {
	Members []string `json:"members"`
}

// sharing says who may use an asset beside its owner. A member has one role and
// a link at most one, so no stored value can say otherwise.
type sharing struct {
	Members     map[string]role `json:"members"` // VIEWER or EDITOR
	Link        role            `json:"link"`
	LinkMembers []string        `json:"linkMembers"`
}

// role is a basic role. Each one can do all that the roles below it can. The
// database keeps these numbers.
type role int

const (
	none role = iota
	viewer
	editor
	owner
)

const (
	domainText = `([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}`
	emailText  = `[a-z0-9._%+'-]{1,64}@` + domainText
)

var (
	assetName  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	email      = regexp.MustCompile(`^` + emailText + `$`)
	person     = regexp.MustCompile(`^(user|group|serviceAccount):` + emailText + `$|^domain:` + domainText + `$`)
	linkMember = regexp.MustCompile(`^allUsers$|^domain:` + domainText + `$`)
)

// LoadAssets reads and checks the operator's file. A file with anything wrong
// is refused whole.
func LoadAssets(path string) (*AssetsFile, error) {
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("it must be a regular file, not a link or device")
	}
	var data []byte
	if err == nil {
		var file *os.File
		if file, err = os.Open(path); err == nil {
			defer file.Close()
			data, err = io.ReadAll(io.LimitReader(file, fileLimit+1))
		}
	}
	if err == nil && len(data) > fileLimit {
		err = fmt.Errorf("it is larger than %d bytes", fileLimit)
	}
	if err != nil {
		return nil, fmt.Errorf("Data Studio assets file: %w", err)
	}
	assets, err := parseAssets(data)
	if err != nil {
		return nil, fmt.Errorf("Data Studio assets file: %w", err)
	}
	return assets, nil
}

func parseAssets(data []byte) (*AssetsFile, error) {
	var file AssetsFile
	if !jsonwire.ValidUnicode(data) {
		return nil, errors.New("it is not valid UTF-8")
	}
	if err := jsonwire.Object(data, &file); err != nil {
		return nil, err
	}
	if !address(&file.User) {
		return nil, errors.New("user must be the email address of a Data Studio user")
	}
	if len(file.Assets) > maxAssets {
		return nil, fmt.Errorf("at most %d assets are supported", maxAssets)
	}
	seen := map[string]bool{}
	for i := range file.Assets {
		a := &file.Assets[i]
		if err := a.check(); err != nil {
			return nil, fmt.Errorf("asset %d: %w", i+1, err)
		}
		if _, err := share(a.Owner, a.Permissions); err != nil {
			return nil, fmt.Errorf("asset %d: %w", i+1, err)
		}
		if seen[a.Name] {
			return nil, fmt.Errorf("asset %d: the name %s is used twice", i+1, a.Name)
		}
		seen[a.Name] = true
	}
	return &file, nil
}

// address lowers the letters of an email address, which has no letter case here.
func address(text *string) bool {
	*text = strings.ToLower(*text)
	return email.MatchString(*text)
}

func (a *Asset) check() error {
	switch {
	case !assetName.MatchString(a.Name):
		return errors.New("name must have 1 to 100 letters, digits, hyphens or underscores")
	case a.AssetType != "REPORT" && a.AssetType != "DATA_SOURCE":
		return errors.New("assetType must be REPORT or DATA_SOURCE")
	case strings.TrimSpace(a.Title) == "" || utf8.RuneCountInString(a.Title) > maxTitle:
		return fmt.Errorf("title must have 1 to %d characters", maxTitle)
	case a.Description != "" && a.AssetType != "REPORT":
		return errors.New("only a REPORT has a description")
	case utf8.RuneCountInString(a.Description) > maxDescription:
		return fmt.Errorf("description must have at most %d characters", maxDescription)
	case utf8.RuneCountInString(a.Folder) > maxPlace || utf8.RuneCountInString(a.Workspace) > maxPlace:
		return fmt.Errorf("folder and workspace must have at most %d characters", maxPlace)
	case !address(&a.Owner) || !address(&a.Creator):
		return errors.New("owner and creator must be email addresses")
	case a.CreateTime == "" || a.UpdateTime == "":
		return errors.New("createTime and updateTime are required")
	}
	for _, text := range []*string{&a.CreateTime, &a.UpdateTime, &a.UpdateByMeTime, &a.LastViewByMeTime, &a.LastAccessTime} {
		if *text == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, *text)
		if err != nil {
			return errors.New("times must be RFC 3339 timestamps")
		}
		// One width for all times, so that their text sorts by time.
		*text = t.UTC().Format("2006-01-02T15:04:05Z")
	}
	return nil
}

// share reads the roles of a Permissions message. The file and the methods that
// change permissions take the same rules from here.
func share(ownerEmail string, roles map[string]memberSet) (sharing, error) {
	s, count := sharing{Members: map[string]role{}}, 0
	for _, name := range slices.Sorted(maps.Keys(roles)) {
		members := roles[name].Members
		if name == "OWNER" {
			if len(members) != 1 || lower(members[0]) != "user:"+ownerEmail {
				return s, invalid("The OWNER role cannot be updated.")
			}
			continue
		}
		if count += len(members); count > maxMembers {
			return s, invalid("An asset takes at most %d members besides its owner.", maxMembers)
		}
		if err := s.add(ownerEmail, name, members); err != nil {
			return s, err
		}
	}
	return s, nil
}

// add gives members one more role. It refuses a member that has another one.
func (s *sharing) add(ownerEmail, name string, members []string) error {
	granted := map[string]role{"VIEWER": viewer, "EDITOR": editor, "LINK_VIEWER": viewer, "LINK_EDITOR": editor}[name]
	if granted == none {
		return invalid("The role must be VIEWER, EDITOR, LINK_VIEWER or LINK_EDITOR. The OWNER role cannot be updated.")
	}
	link := strings.HasPrefix(name, "LINK_")
	if link && len(members) > 0 && s.Link != none && s.Link != granted {
		return invalid("An asset has a LINK_VIEWER or a LINK_EDITOR role, not both.")
	}
	for _, member := range members {
		member = lower(member)
		if link {
			if !linkMember.MatchString(member) {
				return invalid("Member %.100q of role %s must be allUsers or domain:.", member, name)
			}
			if s.Link = granted; !slices.Contains(s.LinkMembers, member) {
				s.LinkMembers = append(s.LinkMembers, member)
			}
			continue
		}
		if !person.MatchString(member) {
			return invalid("Member %.100q must be user:, group: or serviceAccount: with an email address, or domain:.", member)
		}
		if held := s.Members[member]; member == "user:"+ownerEmail || held != none && held != granted {
			return invalid("Member %.100q already has another role.", member)
		}
		s.Members[member] = granted
	}
	return nil
}

// lower lowers the letters of the address in a member, not those of its prefix.
func lower(member string) string {
	kind, rest, _ := strings.Cut(member, ":")
	if rest == "" {
		return member
	}
	return kind + ":" + strings.ToLower(rest)
}

// roleOf is the role of a user by the asset itself or, for a caller who names
// the asset, also by its link. The simulator knows no members of a group, so a
// group gives nobody access. Trash is out of reach of viewers.
func (a *stored) roleOf(user string, link bool) role {
	if a.Owner == user {
		return owner
	}
	_, domain, _ := strings.Cut(user, "@")
	held := max(a.Sharing.Members["user:"+user], a.Sharing.Members["domain:"+domain])
	if link && (slices.Contains(a.Sharing.LinkMembers, "allUsers") || slices.Contains(a.Sharing.LinkMembers, "domain:"+domain)) {
		held = max(held, a.Sharing.Link)
	}
	if a.Trashed && held < editor {
		return none
	}
	return held
}

// permissions is the Permissions message of an asset.
func (a *stored) permissions() map[string]any {
	roles := map[string]memberSet{"OWNER": {[]string{"user:" + a.Owner}}}
	for _, member := range slices.Sorted(maps.Keys(a.Sharing.Members)) {
		name := map[role]string{viewer: "VIEWER", editor: "EDITOR"}[a.Sharing.Members[member]]
		roles[name] = memberSet{append(roles[name].Members, member)}
	}
	if len(a.Sharing.LinkMembers) > 0 {
		roles[map[role]string{viewer: "LINK_VIEWER", editor: "LINK_EDITOR"}[a.Sharing.Link]] = memberSet{a.Sharing.LinkMembers}
	}
	return map[string]any{"permissions": roles, "etag": a.etag()}
}
