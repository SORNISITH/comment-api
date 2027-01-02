package commentapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbconnector "github.com/SORNISITH/db-connector"
	"github.com/gin-gonic/gin"
)

type headerAuth struct{}

func (headerAuth) CurrentUser(c *gin.Context) (authapi.User, bool) {
	id := c.GetHeader("X-User")
	return authapi.User{ID: id, Username: id, Email: id + "@example.com"}, id != ""
}
func (headerAuth) InjectUser() gin.HandlerFunc { return func(*gin.Context) {} }
func (a headerAuth) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := a.CurrentUser(c); !ok {
			c.AbortWithStatus(http.StatusUnauthorized)
		}
	}
}

func call(t *testing.T, r http.Handler, user, method, path, body string, status int, into any) string {
	t.Helper()
	q := httptest.NewRequest(method, path, strings.NewReader(body))
	q.Header.Set("X-User", user)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, q)
	if w.Code != status {
		t.Fatalf("%s %s %s: %d, want %d: %s", user, method, path, w.Code, status, w.Body)
	}
	if into != nil {
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			t.Fatal(err, w.Body)
		}
	}
	return w.Body.String()
}

func onlyBoss(c *gin.Context) {
	if c.GetHeader("X-User") != "boss" {
		c.AbortWithStatus(http.StatusForbidden)
	}
}

func TestComments(t *testing.T) {
	gin.SetMode(gin.TestMode)
	eachDatabase(t, func(t *testing.T, db *sql.DB, dialect, table string) {
		r, told := gin.New(), 0
		m := New(Config{Router: r, Auth: headerAuth{}, DB: db, Dialect: dialect, Table: table, MaxPerHour: 4, Admin: onlyBoss,
			OnNew: func(context.Context, Comment) { told++ },
			Owns:  func(_ context.Context, userID, _ string) bool { return userID == "boss" },
			Check: func(_ context.Context, _ authapi.User, c *Comment) error {
				if !strings.HasPrefix(c.Topic, "post:") {
					return errors.New("no such post")
				}
				return nil
			}})
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		const path = "/api/comments"
		for user, want := range map[string]bool{"": false, "ann": false, "boss": true} {
			var page struct{ Own bool }
			if call(t, r, user, "GET", path+"?topic=post:a", "", 200, &page); page.Own != want {
				t.Error("own page of ", user)
			}
		}
		call(t, r, "", "POST", path, `{"topic":"post:a","text":"hi"}`, 401, nil)
		call(t, r, "ann", "POST", path, `{"topic":"post:a","text":" "}`, 400, nil)
		call(t, r, "ann", "POST", path, `{"topic":"post:a","text":"x","stars":6}`, 400, nil)
		call(t, r, "ann", "POST", path, `{"topic":"none","text":"x"}`, 403, nil)
		var first Comment
		call(t, r, "ann", "POST", path, `{"topic":"post:ភ្នំពេញ","text":"ល្អ","stars":4,"approved":true}`, 200, &first)
		if first.Approved || first.Name != "ann" || told != 1 {
			t.Fatalf("%+v %d", first, told)
		}
		call(t, r, "ann", "POST", path, `{"topic":"post:ភ្នំពេញ","stars":1}`, 409, nil)
		call(t, r, "ann", "POST", path, `{"topic":"post:ភ្នំពេញ","text":"without stars"}`, 200, nil)
		list := func(user string) (page struct {
			Items []Comment
			Stars Summary
			Mine  []string
		}) {
			t.Helper()
			if text := call(t, r, user, "GET", path+"?topic="+url.QueryEscape("post:ភ្នំពេញ"), "", 200, &page); strings.Contains(text, "@example.com") {
				t.Error("an email is public: ", text)
			}
			return page
		}
		if page := list(""); len(page.Items) != 0 || page.Stars.Count != 0 {
			t.Error("a waiting comment is public")
		}
		if page := list("ann"); len(page.Items) != 2 || len(page.Mine) != 2 {
			t.Error("ann does not see the own comments")
		}
		call(t, r, "ann", "PUT", path+"/admin/"+first.ID, `{"approved":true}`, 403, nil)
		call(t, r, "boss", "PUT", path+"/admin/none", `{"approved":true}`, 404, nil)
		call(t, r, "boss", "PUT", path+"/admin/"+first.ID, `{"approved":true,"reply":"thanks"}`, 200, nil)
		all := []Comment{}
		call(t, r, "boss", "GET", path+"/admin?all=1", "", 200, &all)
		if !slices.ContainsFunc(all, func(c Comment) bool { return c.ID == first.ID && c.Approved }) {
			t.Error("the owner does not see an approved comment: ", all)
		}
		call(t, r, "ann", "GET", path+"/admin?all=1", "", 403, nil)
		call(t, r, "bob", "POST", path, `{"topic":"post:ភ្នំពេញ","stars":1}`, 200, &first)
		if _, err := m.Change(t.Context(), first.ID, true, ""); err != nil {
			t.Fatal(err)
		}
		if page := list(""); len(page.Items) != 2 || page.Stars.Average != 2.5 || page.Stars.Count != 2 {
			t.Errorf("%+v", page)
		}
		call(t, r, "ann", "DELETE", path+"/"+first.ID, "", 404, nil)
		// Answers: one level, waiting for the owner like every comment, gone with their comment.
		var answer, second Comment
		call(t, r, "ann", "POST", path, `{"parent":"`+first.ID+`","text":"why?","stars":5}`, 200, &answer)
		call(t, r, "ann", "POST", path, `{"parent":"`+first.ID+`","text":" "}`, 400, nil)
		call(t, r, "bob", "POST", path, `{"parent":"`+answer.ID+`","text":"so"}`, 404, nil) // not visible yet
		if page := list(""); len(page.Items) != 2 || len(page.Items[0].Answers) != 0 {
			t.Errorf("%+v", page)
		}
		if _, err := m.Change(t.Context(), answer.ID, true, ""); err != nil {
			t.Fatal(err)
		}
		call(t, r, "bob", "POST", path, `{"parent":"`+answer.ID+`","text":"so"}`, 200, &second)
		if page := list("bob"); answer.Stars != 0 || answer.Topic != first.Topic || len(page.Items) != 2 || len(page.Items[0].Answers) != 2 || !slices.ContainsFunc(page.Items[0].Answers, func(c Comment) bool { return c.ID == second.ID }) || page.Stars.Count != 2 {
			t.Errorf("%+v", page)
		}
		call(t, r, "bob", "DELETE", path+"/"+first.ID, "", 204, nil)
		if all, err := m.All(t.Context(), 0); err != nil || slices.ContainsFunc(all, func(c Comment) bool { return c.Parent != "" }) {
			t.Error("answers without their comment: ", all, err)
		}
		call(t, r, "ann", "POST", path, `{"topic":"post:b","text":"3"}`, 200, nil)
		call(t, r, "ann", "POST", path, `{"topic":"post:b","text":"4"}`, 200, nil)
		call(t, r, "ann", "POST", path, `{"topic":"post:b","text":"5"}`, 429, nil)
		if waiting, err := m.Waiting(t.Context()); err != nil || len(waiting) != 3 {
			t.Error(len(waiting), err)
		}
		if err := m.DeleteUser(t.Context(), "ann"); err != nil || len(list("ann").Items) != 0 {
			t.Error("comments left", err)
		}
	})
}

func eachDatabase(t *testing.T, test func(t *testing.T, db *sql.DB, dialect, table string)) {
	for name, dsn := range map[string]string{
		"sqlite":   filepath.Join(t.TempDir(), "test.db"),
		"postgres": env("DB_TEST_POSTGRES_DSN", "postgres://nzshare:nzshare@127.0.0.1:5432/nzshare?sslmode=disable"),
		"mysql":    env("DB_TEST_MYSQL_DSN", "nzshare:nzshare@tcp(127.0.0.1:3306)/nzshare?parseTime=true"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: dbconnector.Dialect(name), DSN: dsn})
			if err != nil {
				if name == "sqlite" {
					t.Fatal(err)
				}
				t.Skip("no server: ", err)
			}
			table := fmt.Sprintf("nz_test_%d", time.Now().UnixNano()%1e10)
			t.Cleanup(func() {
				if _, err := db.DB.Exec("DROP TABLE IF EXISTS " + table); err != nil {
					t.Error(err)
				}
				db.Close()
			})
			test(t, db.DB, name, table)
		})
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func TestBlockAndReport(t *testing.T) {
	gin.SetMode(gin.TestMode)
	eachDatabase(t, func(t *testing.T, db *sql.DB, dialect, table string) {
		r, told := gin.New(), ""
		m := New(Config{Router: r, Auth: headerAuth{}, DB: db, Dialect: dialect, Table: table, Open: true,
			OnReport: func(_ context.Context, user authapi.User, c Comment, reason string) error {
				told = user.ID + " " + c.Text + " " + reason
				return nil
			}})
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table + "_blocks") })
		const path = "/api/comments"
		var bad, good Comment
		call(t, r, "bob", "POST", path, `{"topic":"post:a","text":"bad"}`, 200, &bad)
		call(t, r, "ann", "POST", path, `{"topic":"post:a","text":"good"}`, 200, &good)
		call(t, r, "bob", "POST", path, `{"parent":"`+good.ID+`","text":"bad answer"}`, 200, nil)
		seen := func(user string) (n, blocked int) {
			var page struct {
				Items   []Comment
				Blocked int
			}
			call(t, r, user, "GET", path+"?topic=post:a", "", 200, &page)
			for _, c := range page.Items {
				n += 1 + len(c.Answers)
			}
			return n, page.Blocked
		}
		call(t, r, "ann", "POST", path+"/"+bad.ID+"/report", `{"reason":""}`, 400, nil)
		call(t, r, "ann", "POST", path+"/"+bad.ID+"/report", `{"reason":"rude"}`, 204, nil)
		if told != "ann bad rude" {
			t.Error("report: ", told)
		}
		call(t, r, "ann", "POST", path+"/"+good.ID+"/block", "", 400, nil)
		for range 2 {
			call(t, r, "ann", "POST", path+"/"+bad.ID+"/block", "", 204, nil)
		}
		if n, blocked := seen("ann"); n != 1 || blocked != 1 {
			t.Error("ann sees ", n, blocked)
		}
		if n, blocked := seen("carl"); n != 3 || blocked != 0 {
			t.Error("carl sees ", n, blocked)
		}
		call(t, r, "ann", "DELETE", path+"/blocks", "", 204, nil)
		if n, _ := seen("ann"); n != 3 {
			t.Error("unblocked: ", n)
		}
	})
}
