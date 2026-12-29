package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fernandoamerico/dimy/db"
	"github.com/golang-jwt/jwt/v5"
)

// Runs on a throwaway SQLite file, or on PostgreSQL when TEST_DATABASE_URL is
// set. WARNING: that database's public schema is dropped.
func setup(t *testing.T) *httptest.Server {
	t.Helper()
	log.SetOutput(io.Discard)
	t.Setenv("SESSION_SECRET", "test-secret-test-secret-test-secret")
	t.Setenv("UPLOAD_DIR", t.TempDir())
	if url := os.Getenv("TEST_DATABASE_URL"); url != "" {
		reset, err := sql.Open("pgx", url)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reset.Exec("DROP SCHEMA public CASCADE; CREATE SCHEMA public"); err != nil {
			t.Fatal(err)
		}
		reset.Close()
		t.Setenv("DATABASE_URL", url)
	} else {
		t.Setenv("DATABASE_URL", "file:"+t.TempDir()+"/test.db")
	}
	if err := db.Reconnect(); err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(fstest.MapFS{"frontend/out/index.html": {Data: []byte("panel")}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(func() { server.Close(); db.Instance.Close() })
	return server
}

type client struct {
	t           *testing.T
	url         string
	cookie, key string
}

type reply struct {
	code   int
	body   []byte
	header http.Header
}

func (c client) do(method, path string, body any) reply {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.url+path, reader)
	return c.send(req)
}

func (c client) send(req *http.Request) reply {
	c.t.Helper()
	if c.cookie != "" {
		req.AddCookie(&http.Cookie{Name: "dimy_session", Value: c.cookie})
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return reply{res.StatusCode, b, res.Header}
}

func (c client) want(code int, method, path string, body any) reply {
	c.t.Helper()
	r := c.do(method, path, body)
	if r.code != code {
		c.t.Fatalf("%s %s = %d %s, want %d", method, path, r.code, r.body, code)
	}
	return r
}

func field(t *testing.T, r reply, name string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("bad JSON %s", r.body)
	}
	s, _ := m[name].(string)
	return s
}

func login(c client, email, password string) client {
	c.t.Helper()
	r := c.want(200, "POST", "/api/auth/login", map[string]string{"email": email, "password": password})
	c.cookie = strings.SplitN(strings.TrimPrefix(r.header.Get("Set-Cookie"), "dimy_session="), ";", 2)[0]
	return c
}

func newAdmin(t *testing.T) (client, client) {
	t.Helper()
	anon := client{t: t, url: setup(t).URL}
	anon.want(201, "POST", "/api/auth/setup", map[string]string{
		"name": "Admin", "email": "admin@test.dev", "password": "password123", "confirmPassword": "password123", "projectName": "Test",
	})
	return anon, login(anon, "admin@test.dev", "password123")
}

func apiKey(admin client, role string) client {
	r := admin.want(201, "POST", "/api/system/api-keys", map[string]string{"name": role, "role": role})
	return client{t: admin.t, url: admin.url, key: field(admin.t, r, "key")}
}

func forge(t *testing.T, secret, userID string) string {
	t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId": userID, "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestSessions(t *testing.T) {
	anon, admin := newAdmin(t)
	me := admin.want(200, "GET", "/api/auth/me", nil)
	if strings.Contains(string(me.body), "password") {
		t.Fatalf("password field leaked: %s", me.body)
	}

	forged := anon
	forged.cookie = forge(t, "dimy-super-secret-key-change-me", field(t, me, "id"))
	forged.want(401, "GET", "/api/auth/me", nil)

	gone := anon
	gone.cookie = forge(t, os.Getenv("SESSION_SECRET"), "usr_missing")
	gone.want(401, "GET", "/api/auth/me", nil)
}

func TestLoginRateLimit(t *testing.T) {
	anon, _ := newAdmin(t)
	bad := map[string]string{"email": "victim@test.dev", "password": "wrong-password"}
	for i := 0; i < 10; i++ {
		anon.want(401, "POST", "/api/auth/login", bad)
	}
	anon.want(429, "POST", "/api/auth/login", bad)
}

func TestRoles(t *testing.T) {
	_, admin := newAdmin(t)
	user := func(email, role string) map[string]string {
		return map[string]string{"name": "U", "email": email, "password": "password123", "role": role}
	}
	admin.want(201, "POST", "/api/users", user("it@test.dev", "it_manager"))
	admin.want(201, "POST", "/api/users", user("mgr@test.dev", "manager"))
	admin.want(400, "POST", "/api/users", user("x@test.dev", "root"))

	it := login(client{t: t, url: admin.url}, "it@test.dev", "password123")
	it.want(403, "POST", "/api/users", user("evil@test.dev", "admin"))
	self := field(t, it.want(200, "GET", "/api/auth/me", nil), "id")
	it.want(403, "PUT", "/api/users/"+self, user("it@test.dev", "admin"))

	adminID := field(t, admin.want(200, "GET", "/api/auth/me", nil), "id")
	admin.want(409, "PUT", "/api/users/"+adminID, user("admin@test.dev", "manager"))

	admin.want(200, "POST", "/api/system/config", map[string]string{"key": "supabase_storage_key", "value": "s3cret"})
	mgr := login(client{t: t, url: admin.url}, "mgr@test.dev", "password123")
	mgr.want(403, "GET", "/api/system/config?key=supabase_storage_key", nil)
	mgr.want(403, "POST", "/api/system/config", map[string]string{"key": "r2_bucket", "value": "mine"})
	admin.want(200, "GET", "/api/system/config?key=supabase_storage_key", nil)

	// Uninstalling asks for the password of whoever is logged in.
	it.want(201, "POST", "/api/extensions/install", map[string]string{"id": "demo"})
	it.want(409, "POST", "/api/extensions/install", map[string]string{"id": "demo"})
	it.want(401, "POST", "/api/extensions/uninstall/demo", map[string]string{"password": "nope-nope"})
	it.want(200, "POST", "/api/extensions/uninstall/demo", map[string]string{"password": "password123"})
}

func TestContent(t *testing.T) {
	anon, admin := newAdmin(t)
	col := field(t, admin.want(201, "POST", "/api/schema/collections", map[string]any{
		"name": "Posts", "slug": "posts", "metadata": `{"visibility":"public"}`,
	}), "id")
	writer, reader := apiKey(admin, "write"), apiKey(admin, "read")

	got := anon.want(200, "GET", "/api/content/collections/posts", nil)
	if strings.Contains(string(got.body), "0001-01-01") {
		t.Fatalf("collection dates not parsed: %s", got.body)
	}

	doc := func(data map[string]any) map[string]any { return map[string]any{"collectionId": col, "data": data} }
	create := func(data map[string]any) string {
		return field(t, writer.want(201, "POST", "/api/content/documents", doc(data)), "id")
	}
	reader.want(403, "POST", "/api/content/documents", doc(map[string]any{}))
	create(map[string]any{"_title": "B", "_slug": "b", "_status": "published", "_publishDate": "2026-02-01", "featured": true})
	create(map[string]any{"_title": "A", "_slug": "a", "_publishDate": "2026-01-01", "n": 2})
	postDraft := create(map[string]any{"_title": "C", "_slug": "c", "_status": "draft"})
	pageDraft := create(map[string]any{"title": "D", "slug": "d", "status": "draft"})

	list := func(c client, query string) (string, string) {
		r := c.want(200, "GET", "/api/content/documents?collectionId="+col+query, nil)
		var docs []struct{ Data map[string]any }
		if err := json.Unmarshal(r.body, &docs); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, d := range docs {
			names = append(names, fmt.Sprint(d.Data["_slug"], d.Data["slug"]))
		}
		return strings.ReplaceAll(strings.Join(names, " "), "<nil>", ""), r.header.Get("X-Total-Count")
	}
	check := func(c client, query, names, total string) {
		t.Helper()
		if n, tot := list(c, query); n != names || tot != total {
			t.Errorf("%q = %q total %s, want %q total %s", query, n, tot, names, total)
		}
	}
	check(anon, "&sort=title&order=asc", "a b", "2")
	check(reader, "&sort=title&order=asc", "a b", "2")
	check(writer, "&sort=title&order=asc", "a b c d", "4")
	check(admin, "&sort=title&order=asc", "a b c d", "4")
	check(anon, "&slug=a", "a", "1")
	check(anon, "&slug=c", "", "0")
	check(writer, "&slug=d", "d", "1")
	check(anon, "&where.featured=true", "b", "1")
	check(anon, "&where.n=2", "a", "1")
	check(anon, "&sort=title&order=asc&limit=1&page=2", "b", "2")
	check(anon, "&where._slug=a&sort=publishDate", "a", "1")
	anon.want(400, "GET", "/api/content/documents?collectionId="+col+"&where.a')--=1", nil)
	anon.want(400, "GET", "/api/content/documents?collectionId="+col+"&sort=data", nil)

	for _, id := range []string{postDraft, pageDraft} {
		anon.want(404, "GET", "/api/content/documents/"+id, nil)
		reader.want(404, "GET", "/api/content/documents/"+id, nil)
		admin.want(200, "GET", "/api/content/documents/"+id, nil)
	}

	writer.want(400, "PUT", "/api/content/documents/"+postDraft, map[string]any{})
	writer.want(404, "PUT", "/api/content/documents/missing", doc(map[string]any{}))
	writer.want(200, "PUT", "/api/content/documents/"+postDraft, map[string]any{"data": map[string]any{"_status": "published"}})
	anon.want(200, "GET", "/api/content/documents/"+postDraft, nil)
	writer.want(400, "POST", "/api/content/documents", map[string]any{"collectionId": "missing", "data": map[string]any{}})
}

func upload(c client, name string, content []byte) reply {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, _ := form.CreateFormFile("file", name)
	part.Write(content)
	form.Close()
	req, _ := http.NewRequest("POST", c.url+"/api/upload", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	return c.send(req)
}

func TestUploads(t *testing.T) {
	anon, admin := newAdmin(t)
	if r := upload(anon, "a.png", []byte("x")); r.code != 401 {
		t.Fatalf("anonymous upload = %d", r.code)
	}
	if r := upload(admin, "page.html", []byte("<script>")); r.code != 415 {
		t.Fatalf("html upload = %d", r.code)
	}
	t.Setenv("UPLOAD_MAX_MB", "1")
	if r := upload(admin, "big.png", make([]byte, 2<<20)); r.code != 413 {
		t.Fatalf("big upload = %d %s", r.code, r.body)
	}
	r := upload(admin, "../my logo.svg", []byte("<svg/>"))
	if r.code != 200 {
		t.Fatalf("upload = %d %s", r.code, r.body)
	}
	url := field(t, r, "url")
	served := anon.want(200, "GET", url, nil)
	if string(served.body) != "<svg/>" || !strings.Contains(served.header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("served %s with %v", served.body, served.header)
	}
	anon.want(404, "GET", "/uploads/", nil)
	anon.want(404, "GET", "/uploads/.env", nil)
}

func TestCORS(t *testing.T) {
	t.Setenv("ALLOWED_ORIGINS", "https://ok.dev")
	url := setup(t).URL
	for origin, want := range map[string]string{"https://ok.dev": "https://ok.dev", "https://evil.dev": "*"} {
		req, _ := http.NewRequest("GET", url+"/api/config", nil)
		req.Header.Set("Origin", origin)
		r := client{t: t}.send(req)
		credentials := r.header.Get("Access-Control-Allow-Credentials")
		if r.header.Get("Access-Control-Allow-Origin") != want || (credentials == "true") != (want != "*") {
			t.Errorf("%s: %v", origin, r.header)
		}
	}
}
