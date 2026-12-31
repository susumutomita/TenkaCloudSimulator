package server

import (
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

func TestECRRegistryPassword(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.db")
	handler, closeServer, err := New(state)
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()
	operator := strings.Repeat("x", 64)
	a, err := NewAccess(handler, operator, false)
	if err != nil {
		t.Fatal(err)
	}
	const endpoint = "http://127.0.0.1:4566/"
	const host = "000000000000.dkr.ecr.us-east-1.amazonaws.com"
	now := time.Now()
	a.sdk = aws.NewSTSAuthorityWithClock(operator, func() time.Time { return now })
	query := func(action string, fields url.Values) []byte {
		t.Helper()
		service := "iam"
		fields.Set("RoleName", "publisher")
		fields.Set("Version", "2010-05-08")
		if action == "AssumeRole" {
			service = "sts"
			fields.Del("RoleName")
			fields.Set("Version", "2011-06-15")
		}
		fields.Set("Action", action)
		body := fields.Encode()
		r := httptest.NewRequest("POST", endpoint, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, signSDKRequest(r, body, "TCSIMOPERATOR", operator, "", service))
		if w.Code != 200 {
			t.Fatal(action, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	query("CreateRole", url.Values{"AssumeRolePolicyDocument": {`{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"AWS":"arn:aws:iam::999999999999:root"}}}`}})
	query("PutRolePolicy", url.Values{"PolicyName": {"publish"}, "PolicyDocument": {`{"Version":"2012-10-17","Statement":[
			{"Effect":"Allow","Action":"ecr:GetAuthorizationToken","Resource":"*"},
			{"Effect":"Allow","Action":["ecr:InitiateLayerUpload","ecr:UploadLayerPart"],"Resource":"arn:aws:ecr:us-east-1:000000000000:repository/team/app"}]}`}})
	issue := func() string {
		t.Helper()
		var result struct {
			Credentials struct {
				Key                           string `xml:"AccessKeyId"`
				SecretAccessKey, SessionToken string
			} `xml:"AssumeRoleResult>Credentials"`
		}
		if err := xml.Unmarshal(query("AssumeRole", url.Values{"RoleArn": {"arn:aws:iam::000000000000:role/publisher"}, "RoleSessionName": {"login"}}), &result); err != nil {
			t.Fatal(err)
		}
		c := result.Credentials
		return ecrLogin(t, a, now, aws.STSCredentials{AccessKeyID: c.Key, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken})
	}
	check := func(t *testing.T, method, registry, path, token string, want int) *httptest.ResponseRecorder {
		t.Helper()
		body := ""
		if method == "PATCH" {
			body = "x"
		}
		r := httptest.NewRequest(method, "https://"+registry+path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Basic "+token)
		}
		w := httptest.NewRecorder()
		a.serveInstance(w, r)
		if w.Code != want || want == 401 && !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Basic ") {
			t.Fatal(method, registry, path, w.Code, w.Body)
		}
		return w
	}
	check(t, "GET", host, "/v2/", "", 401)
	admin := ecrLogin(t, a, now, aws.STSCredentials{AccessKeyID: "TCSIMOPERATOR", SecretAccessKey: operator})
	check(t, "GET", host, "/v2/", admin, 401)
	token := issue()
	check(t, "GET", host, "/v2/", token, 200)
	check(t, "GET", "000000000000.dkr.ecr.eu-west-1.amazonaws.com", "/v2/", token, 401)
	check(t, "GET", "111122223333.dkr.ecr.us-east-1.amazonaws.com", "/v2/", token, 401)
	check(t, "POST", host, "/v2/team/app/blobs/uploads/", token, 404) // allowed but absent
	check(t, "POST", host, "/v2/team/other/blobs/uploads/", token, 403)
	now = now.Add(12*time.Hour - time.Second)
	check(t, "GET", host, "/v2/", token, 200)
	now = now.Add(time.Second)
	check(t, "GET", host, "/v2/", token, 401)
	now = time.Now()
	token = issue()
	t.Run("file-backed registry capacity", func(t *testing.T) {
		const body = `{"repositoryName":"team/app"}`
		r := httptest.NewRequest("POST", endpoint, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-amz-json-1.1")
		r.Header.Set("X-Amz-Target", "AmazonEC2ContainerRegistry_V20150921.CreateRepository")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, signSDKRequest(r, body, "TCSIMOPERATOR", operator, "", "ecr"))
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
		at := check(t, "POST", host, "/v2/team/app/blobs/uploads/", token, 202).Header().Get("Location")
		// Seed the byte count of this unfinished upload, then send the last two bytes through the guest route.
		db, err := sql.Open("sqlite3", state)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err = db.Exec("UPDATE aws_ecr_blobs SET size=? WHERE upload IS NOT NULL", int64(4<<30)-1); err != nil {
			t.Fatal(err)
		}
		check(t, "PATCH", host, at, token, 202)
		if refusal := check(t, "PATCH", host, at, token, 403); !strings.Contains(refusal.Body.String(), "4096 MiB") {
			t.Fatal(refusal.Body)
		}
	})
	query("DeleteRolePolicy", url.Values{"PolicyName": {"publish"}})
	check(t, "POST", host, "/v2/team/app/blobs/uploads/", token, 403)
	query("DeleteRole", url.Values{})
	check(t, "GET", host, "/v2/", token, 401)
}

func ecrLogin(t *testing.T, a *Access, now time.Time, c aws.STSCredentials) string {
	t.Helper()
	r := httptest.NewRequest("POST", "http://127.0.0.1:4566/", strings.NewReader("{}"))
	r.Header.Set("Content-Type", "application/x-amz-json-1.1")
	r.Header.Set("X-Amz-Target", "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken")
	w := httptest.NewRecorder()
	signSDKRequest(r, "{}", c.AccessKeyID, c.SecretAccessKey, c.SessionToken, "ecr")
	if c.SessionToken == "" {
		a.ServeHTTP(w, r)
	} else {
		a.serveInstance(w, r)
	}
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var result struct {
		AuthorizationData []struct {
			AuthorizationToken string
			ExpiresAt          float64
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.AuthorizationData) != 1 {
		t.Fatal("invalid registry response", err, len(result.AuthorizationData))
	}
	if int64(result.AuthorizationData[0].ExpiresAt) != now.Add(12*time.Hour).Unix() {
		t.Fatal("unexpected registry password lifetime", result.AuthorizationData[0].ExpiresAt, now.Add(12*time.Hour).Unix())
	}
	return result.AuthorizationData[0].AuthorizationToken
}
