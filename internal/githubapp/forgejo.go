package githubapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Only these fields of the public fixtures are visible to the app. In
// particular, Forgejo's email addresses and local URLs never enter a reply.
type account struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
	Type  string `json:"type"`
}

type repository struct {
	ID            int64   `json:"id"`
	Name          string  `json:"name"`
	FullName      string  `json:"full_name"`
	Owner         account `json:"owner"`
	Private       bool    `json:"private"`
	DefaultBranch string  `json:"default_branch"`
	CloneURL      string  `json:"clone_url"`
	HTMLURL       string  `json:"html_url"`
}

type branch struct {
	Name   string `json:"name"`
	Commit struct {
		SHA string `json:"sha"`
	} `json:"commit"`
	Protected bool `json:"protected"`
}

type forgejo struct {
	origin string
	client http.Client
}

var (
	forgejoName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,100}$`)
	objectID    = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	errForgejo  = errors.New("cannot read the public Forgejo fixture")
)

func validName(s string) bool {
	return forgejoName.MatchString(s) && strings.Trim(s, ".") != ""
}

func newForgejo(origin string) (*forgejo, error) {
	const prefix = "http://127.0.0.1:"
	port, err := strconv.ParseUint(strings.TrimPrefix(origin, prefix), 10, 16)
	if err != nil || port == 0 || origin != prefix+strconv.FormatUint(port, 10) {
		return nil, errors.New("expected a Forgejo origin of the form http://127.0.0.1:PORT")
	}
	// A new transport has no proxy. Never follow Forgejo's redirects, even
	// after a repository is renamed, moved to another owner or made private.
	return &forgejo{origin: origin, client: http.Client{
		Transport: &http.Transport{
			DisableCompression: true, MaxConnsPerHost: 4, MaxResponseHeaderBytes: 64 << 10,
			IdleConnTimeout: 15 * time.Second, ResponseHeaderTimeout: 10 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       30 * time.Second,
	}}, nil
}

func (f *forgejo) read(req *http.Request, want string, limit int64) ([]byte, error) {
	req.Header.Set("Accept", want)
	res, err := f.client.Do(req)
	if err != nil {
		return nil, errForgejo
	}
	defer res.Body.Close()
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if res.StatusCode != http.StatusOK || err != nil || media != want || res.ContentLength > limit || res.Header.Get("Content-Encoding") != "" {
		return nil, errForgejo
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(data) == 0 || int64(len(data)) > limit {
		return nil, errForgejo
	}
	return data, nil
}

func (f *forgejo) get(ctx context.Context, path string, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.origin+"/api/v1/"+path, nil)
	if err != nil {
		return errForgejo
	}
	data, err := f.read(req, "application/json", 2<<20)
	if err != nil || json.Unmarshal(data, result) != nil {
		return errForgejo
	}
	return nil
}

type forgejoAccount struct {
	Login      string
	ID         int64
	Type       string
	Visibility string
}

func (a forgejoAccount) public(login string) (account, error) {
	if a.Login != login || a.ID <= 0 || a.Visibility != "public" {
		return account{}, errForgejo
	}
	kind := "User"
	if a.Type == "Organization" {
		kind = a.Type
	}
	return account{Login: login, ID: a.ID, Type: kind}, nil
}

func (f *forgejo) user(ctx context.Context, login string) (account, error) {
	var user forgejoAccount
	if !validName(login) || f.get(ctx, "users/"+login, &user) != nil {
		return account{}, errForgejo
	}
	return user.public(login)
}

func (f *forgejo) repo(ctx context.Context, login, name string) (repository, error) {
	var repo struct {
		ID            int64
		Name          string
		FullName      string `json:"full_name"`
		Owner         forgejoAccount
		Private       *bool
		Internal      bool
		DefaultBranch string `json:"default_branch"`
	}
	full := login + "/" + name
	if !validName(login) || !validName(name) || f.get(ctx, "repos/"+full, &repo) != nil ||
		repo.Name != name || repo.FullName != full || repo.ID <= 0 || repo.Private == nil || *repo.Private || repo.Internal {
		return repository{}, errForgejo
	}
	owner, err := repo.Owner.public(login)
	if err != nil {
		return repository{}, err
	}
	url := "https://github.com/" + full
	return repository{ID: repo.ID, Name: name, FullName: full, Owner: owner,
		DefaultBranch: repo.DefaultBranch, CloneURL: url + ".git", HTMLURL: url}, nil
}

func (r repository) public() bool {
	return !r.Private && r.ID > 0 && r.Owner.ID > 0 && validName(r.Owner.Login) && validName(r.Name) && r.FullName == r.Owner.Login+"/"+r.Name
}

// Forgejo resolves names independently on each request. Check the pin
// again after buffering a branch list or Git response, before releasing it.
func (f *forgejo) refresh(ctx context.Context, pin repository) (repository, error) {
	r, err := f.repo(ctx, pin.Owner.Login, pin.Name)
	if err != nil || r.ID != pin.ID || r.Owner.ID != pin.Owner.ID {
		return repository{}, errForgejo
	}
	return r, nil
}

func (f *forgejo) branches(ctx context.Context, repo repository, page, perPage int) ([]branch, error) {
	if !repo.public() || page < 1 || perPage < 1 || perPage > 100 {
		return nil, errForgejo
	}
	var rows []struct {
		Name      string
		Commit    struct{ ID string }
		Protected bool
	}
	path := fmt.Sprintf("repos/%s/branches?page=%d&limit=%d", repo.FullName, page, perPage)
	if f.get(ctx, path, &rows) != nil || rows == nil || len(rows) > perPage {
		return nil, errForgejo
	}
	out := make([]branch, len(rows))
	for i, row := range rows {
		if row.Name == "" || !objectID.MatchString(row.Commit.ID) {
			return nil, errForgejo
		}
		out[i].Name, out[i].Commit.SHA, out[i].Protected = row.Name, row.Commit.ID, row.Protected
	}
	_, err := f.refresh(ctx, repo)
	return out, err
}

// git serves the two read operations of Git smart HTTP. The caller has
// checked the grant against a fresh repository. Build a new anonymous
// request so no app credentials, cookies or routing headers reach Forgejo.
func (f *forgejo) git(w http.ResponseWriter, r *http.Request, repo repository) {
	const requestType = "application/x-git-upload-pack-request"
	w.Header().Set("Cache-Control", "no-store")
	if !repo.public() || r.URL.IsAbs() || r.URL.Host != "" || r.URL.Opaque != "" || r.URL.RawPath != "" || r.URL.ForceQuery {
		http.NotFound(w, r)
		return
	}
	base := "/" + repo.FullName + ".git/"
	var path, want string
	var body []byte
	switch {
	case r.Method == http.MethodGet && r.URL.Path == base+"info/refs" && r.URL.RawQuery == "service=git-upload-pack" && r.ContentLength == 0:
		path = base + "info/refs?service=git-upload-pack"
		want = "application/x-git-upload-pack-advertisement"
	case r.Method == http.MethodPost && r.URL.Path == base+"git-upload-pack" && r.URL.RawQuery == "" &&
		r.Header.Get("Content-Type") == requestType && r.Header.Get("Content-Encoding") == "":
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		if err != nil {
			http.Error(w, "Invalid Git request", http.StatusRequestEntityTooLarge)
			return
		}
		path = base + "git-upload-pack"
		want = "application/x-git-upload-pack-result"
	default:
		http.NotFound(w, r)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, f.origin+path, bytes.NewReader(body))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPost {
		req.Header.Set("Content-Type", requestType)
	}
	if versions := r.Header.Values("Git-Protocol"); len(versions) != 0 {
		if len(versions) != 1 || (versions[0] != "version=2" && versions[0] != "version=1" && versions[0] != "version=0") {
			http.Error(w, "Unsupported Git protocol", http.StatusBadRequest)
			return
		}
		req.Header.Set("Git-Protocol", versions[0])
	}
	data, err := f.read(req, want, 64<<20)
	if err == nil {
		_, err = f.refresh(r.Context(), repo)
	}
	if err != nil {
		http.Error(w, "Cannot read from Forgejo", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", want)
	_, _ = w.Write(data)
}
