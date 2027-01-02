// Package commentapi:
//
//	comments := commentapi.New(commentapi.Config{Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect), Admin: perms.Require("comments", "manage")})
//	err := comments.Init()
//
// Routes: GET POST /api/comments?topic=post:hello  DELETE /api/comments/:id  /api/comments/admin
// Custom: Config{Check: onlyBuyers, Open: true, UI: commentui.New(commentui.Config{})}
package commentapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbtable "github.com/SORNISITH/db-table"
	"github.com/SORNISITH/kit"
	"github.com/gin-gonic/gin"
)

// Comment [Public]: a comment, or a review when it has stars.
type Comment struct {
	ID        string    `json:"id" db:"id,key,size=40"`
	Topic     string    `json:"topic" db:"topic,size=191,index"` // "post:hello", "product:abc"
	UserID    string    `json:"-" db:"user_id,size=191,index"`
	Once      string    `json:"-" db:"once,size=64,unique"` // one review for each user and topic
	Name      string    `json:"name" db:"name,size=100"`
	Stars     int64     `json:"stars" db:"stars"` // 1 to 5, 0 = a comment without stars
	Text      string    `json:"text" db:"text"`
	Reply     string    `json:"reply" db:"reply"`                 // answer of the owner
	Parent    string    `json:"parent" db:"parent,size=40,index"` // ID of the comment it answers, "" = not an answer
	Answers   []Comment `json:"answers,omitempty" db:"-"`         // oldest first, 200 at most for a page
	Approved  bool      `json:"approved" db:"approved"`
	CreatedAt int64     `json:"created_at" db:"created_at,index"`
}

// Summary [Public]: stars of a topic.
type Summary struct {
	Count   int64   `json:"count"` // approved reviews
	Average float64 `json:"average"`
}

// Frontend [Interface]: mounts the pages; admin is true when the owner has routes.
type Frontend interface {
	Mount(router gin.IRouter, api, login string, admin bool) error
}

// Config [Public]: settings and dependencies.
type Config struct {
	Router     gin.IRouter                                                                  // r, or nil -> no routes
	Auth       authapi.Authenticator                                                        // required with Router
	DB         *sql.DB                                                                      // required
	Dialect    string                                                                       // "sqlite" (default) | "postgres" | "mysql"
	Table      string                                                                       // "nz_comments" (default)
	Prefix     string                                                                       // "/api/comments" (default)
	Open       bool                                                                         // true -> visible at once; false (default): after Approve
	MaxLength  int                                                                          // 2000 (default), letters
	MaxPerHour int                                                                          // 10 (default), comments of one user
	Name       func(ctx context.Context, user authapi.User) (string, error)                 // name to show; the username (default), never the email
	Check      func(ctx context.Context, user authapi.User, c *Comment) error               // the topic exists, the user has bought it; the error is shown to the user
	Owns       func(ctx context.Context, userID, topic string) bool                         // true -> this is the own page or product: the page shows no field for a new comment, only "Reply"; the rule itself is Check
	OnNew      func(ctx context.Context, c Comment)                                         // tell the owner
	OnReport   func(ctx context.Context, user authapi.User, c Comment, reason string) error // somebody reports a comment: tell the staff; nil -> no "Report"
	Admin      gin.HandlerFunc                                                              // perms.Require("comments", "manage"); nil -> no admin routes
	UI         Frontend                                                                     // commentui.New(commentui.Config{}), or nil -> no pages
	Logger     *slog.Logger                                                                 // slog.Default() (default)
}

// Module [Public]: saves comments and reviews.
type Module struct {
	config Config
	table  dbtable.Table[Comment]
	blocks dbtable.Table[block]
}

// Error [Public]: a message for the user with its HTTP status.
type Error struct {
	Status  int
	Message string
}

// Error [Public]: returns the message.
func (e *Error) Error() string { return e.Message }

// ErrNotFound [Public]: there is no such comment.
var ErrNotFound error = &Error{http.StatusNotFound, "comment not found"}

var topicName = regexp.MustCompile(`^[\p{L}\p{M}\p{N}][\p{L}\p{M}\p{N}:/_.~-]{0,190}$`)

// New [Public]: creates the module.
func New(config Config) *Module {
	if config.Dialect == "" {
		config.Dialect = "sqlite"
	}
	if config.Table == "" {
		config.Table = "nz_comments"
	}
	if config.Prefix == "" {
		config.Prefix = "/api/comments"
	}
	if config.MaxLength <= 0 {
		config.MaxLength = 2000
	}
	if config.MaxPerHour <= 0 {
		config.MaxPerHour = 10
	}
	if config.Name == nil {
		config.Name = func(_ context.Context, user authapi.User) (string, error) { return user.Username, nil }
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	return &Module{config, dbtable.Table[Comment]{DB: config.DB, Dialect: config.Dialect, Name: config.Table}, dbtable.Table[block]{DB: config.DB, Dialect: config.Dialect, Name: config.Table + "_blocks"}}
}

// Init [Public]: creates the table and mounts the routes.
func (m *Module) Init() error {
	c := m.config
	if c.DB == nil || c.Router != nil && c.Auth == nil {
		return errors.New("comment-api: DB is required, and Auth with Router")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := errors.Join(m.table.Sync(ctx), m.blocks.Sync(ctx)); err != nil {
		return fmt.Errorf("comment-api: %w", err)
	}
	if c.Router == nil {
		return nil
	}
	r := c.Router.Group(c.Prefix)
	r.GET("", c.Auth.InjectUser(), m.handleList)
	r.POST("", c.Auth.RequireAuth(), m.handleAdd)
	r.DELETE("/:id", c.Auth.RequireAuth(), m.handleDelete)
	r.POST("/:id/block", c.Auth.RequireAuth(), m.handleBlock)
	r.DELETE("/blocks", c.Auth.RequireAuth(), m.handleUnblock)
	if c.OnReport != nil {
		r.POST("/:id/report", c.Auth.RequireAuth(), m.handleReport)
	}
	if c.Admin != nil {
		admin := r.Group("/admin", c.Auth.RequireAuth(), c.Admin)
		admin.GET("", m.handleAll)
		admin.PUT("/:id", m.handleChange)
		admin.DELETE("/:id", m.handleRemove)
	}
	if c.UI != nil {
		login := "/login"
		if auth, ok := c.Auth.(*authapi.Module); ok {
			login = auth.Routes.LoginPage
		}
		return c.UI.Mount(c.Router, c.Prefix, login, c.Admin != nil)
	}
	return nil
}

// Add [Public]: saves a comment of a user; with stars it is a review, one for each topic.
func (m *Module) Add(ctx context.Context, user authapi.User, topic, text string, stars int64) (Comment, error) {
	return m.add(ctx, user, Comment{Topic: topic, Text: text, Stars: stars})
}

// Answer [Public]: saves an answer of a user to a visible comment; an answer to an answer goes to the same comment.
func (m *Module) Answer(ctx context.Context, user authapi.User, id, text string) (Comment, error) {
	found, err := m.table.Find(ctx, "WHERE id = ? AND approved = ?", id, true)
	if err != nil {
		return Comment{}, err
	}
	if len(found) == 0 {
		return Comment{}, ErrNotFound
	}
	parent := found[0].Parent
	if parent == "" {
		parent = found[0].ID
	}
	return m.add(ctx, user, Comment{Topic: found[0].Topic, Text: text, Parent: parent})
}

// add [Private]: checks and saves a comment.
func (m *Module) add(ctx context.Context, user authapi.User, c Comment) (Comment, error) {
	c.ID, c.UserID, c.Approved, c.CreatedAt = strings.ToLower(rand.Text()), user.ID, m.config.Open, time.Now().UnixMilli()
	topic, stars := c.Topic, c.Stars
	if user.ID == "" {
		return c, errors.New("comment-api: the ID of the user is required")
	}
	if !topicName.MatchString(topic) {
		return c, &Error{http.StatusBadRequest, "wrong topic"}
	}
	if stars < 0 || stars > 5 {
		return c, &Error{http.StatusBadRequest, "1 to 5 stars"}
	}
	if err := clean("text", &c.Text, m.config.MaxLength, stars == 0); err != nil {
		return c, err
	}
	name, err := m.config.Name(ctx, user)
	if err != nil {
		return c, err
	}
	if c.Name = strings.TrimSpace(name); c.Name == "" || len([]rune(c.Name)) > 100 {
		c.Name = "User"
	}
	if m.config.Check != nil {
		if err := m.config.Check(ctx, user, &c); err != nil {
			return c, &Error{http.StatusForbidden, err.Error()}
		}
	}
	c.Once = c.ID
	if stars > 0 {
		hash := sha256.Sum256([]byte(user.ID + "\x00" + topic))
		c.Once = hex.EncodeToString(hash[:])
	}
	err = dbtable.Locked(ctx, m.config.DB, m.config.Dialect, m.table.Name+" "+user.ID, func(tx dbtable.Conn) error {
		last, err := m.table.In(tx).Find(ctx, "WHERE user_id = ? AND created_at > ? LIMIT ?", user.ID, c.CreatedAt-time.Hour.Milliseconds(), m.config.MaxPerHour)
		if err != nil {
			return err
		}
		if len(last) >= m.config.MaxPerHour {
			return &Error{http.StatusTooManyRequests, "too many comments, try again later"}
		}
		return m.table.In(tx).Insert(ctx, c)
	})
	var refused *Error
	if errors.As(err, &refused) {
		return c, refused
	}
	if err != nil {
		if old, findErr := m.table.Find(ctx, "WHERE once = ?", c.Once); findErr == nil && len(old) > 0 {
			return c, &Error{http.StatusConflict, "you already wrote a review, delete it first"}
		}
		return c, err
	}
	if m.config.OnNew != nil {
		m.config.OnNew(context.WithoutCancel(ctx), c)
	}
	return c, nil
}

// List [Public]: returns approved comments and the own waiting ones, without people that the user has blocked, newest first; before is a CreatedAt, 0 = newest.
func (m *Module) List(ctx context.Context, topic, userID string, before int64, limit int) ([]Comment, error) {
	if before <= 0 {
		before = 1 << 62
	}
	hidden := " AND user_id NOT IN (SELECT blocked FROM " + m.config.Table + "_blocks WHERE user_id = ?)"
	comments, err := m.table.Find(ctx, "WHERE topic = ? AND parent = '' AND (approved = ? OR user_id = ?) AND created_at < ?"+hidden+" ORDER BY created_at DESC, id LIMIT ?", topic, true, userID, before, userID, min(max(limit, 1), 100))
	if err != nil || len(comments) == 0 {
		return comments, err
	}
	place, args := map[string]int{}, []any{true, userID}
	for i, c := range comments {
		place[c.ID] = i
		args = append(args, c.ID)
	}
	answers, err := m.table.Find(ctx, "WHERE (approved = ? OR user_id = ?) AND parent IN (?"+strings.Repeat(", ?", len(comments)-1)+")"+hidden+" ORDER BY created_at, id LIMIT 200", append(args, userID)...)
	for _, a := range answers {
		c := &comments[place[a.Parent]]
		c.Answers = append(c.Answers, a)
	}
	return comments, err
}

// Stars [Public]: returns the number of approved reviews and their average.
func (m *Module) Stars(ctx context.Context, topic string) (Summary, error) {
	var s Summary
	var sum int64
	query := "SELECT COUNT(*), COALESCE(SUM(stars), 0) FROM " + m.config.Table + " WHERE topic = ? AND approved = ? AND stars > 0"
	if m.config.Dialect == "postgres" {
		query = strings.Replace(strings.Replace(query, "?", "$1", 1), "?", "$2", 1)
	}
	err := m.config.DB.QueryRowContext(ctx, query, topic, true).Scan(&s.Count, &sum)
	if s.Count > 0 {
		s.Average = float64(sum) / float64(s.Count)
	}
	return s, err
}

// Waiting [Public]: returns comments that are not approved, oldest first.
func (m *Module) Waiting(ctx context.Context) ([]Comment, error) {
	return m.table.Find(ctx, "WHERE approved = ? ORDER BY created_at, id LIMIT 100", false)
}

// All [Public]: returns comments of all topics, newest first; before is a CreatedAt, 0 = newest.
func (m *Module) All(ctx context.Context, before int64) ([]Comment, error) {
	if before <= 0 {
		before = 1 << 62
	}
	return m.table.Find(ctx, "WHERE created_at < ? ORDER BY created_at DESC, id LIMIT 100", before)
}

// Change [Public]: approves or hides a comment and saves the answer of the owner.
func (m *Module) Change(ctx context.Context, id string, approved bool, reply string) (Comment, error) {
	if err := clean("reply", &reply, m.config.MaxLength, false); err != nil {
		return Comment{}, err
	}
	if _, err := m.table.Exec(ctx, "UPDATE {t} SET approved = ?, reply = ? WHERE id = ?", approved, reply, id); err != nil {
		return Comment{}, err
	}
	found, err := m.table.Find(ctx, "WHERE id = ?", id)
	if err == nil && len(found) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return Comment{}, err
	}
	return found[0], nil
}

// Delete [Public]: deletes a comment of the user with its answers, any comment with "".
func (m *Module) Delete(ctx context.Context, id, userID string) error {
	n, err := m.table.Exec(ctx, "DELETE FROM {t} WHERE id = ? AND (user_id = ? OR ? = '')", id, userID, userID)
	if err == nil && n == 0 {
		err = ErrNotFound
	}
	if err == nil {
		_, err = m.table.Exec(ctx, "DELETE FROM {t} WHERE parent = ?", id)
	}
	return err
}

// DeleteUser [Public]: deletes all comments of a user, for authapi.Config{OnDelete}.
func (m *Module) DeleteUser(ctx context.Context, userID string) error {
	comments, err := m.table.Find(ctx, "WHERE user_id = ? AND parent = ''", userID)
	for _, c := range comments {
		err = errors.Join(err, m.Delete(ctx, c.ID, userID))
	}
	_, last := m.table.Exec(ctx, "DELETE FROM {t} WHERE user_id = ?", userID)
	_, blocks := m.blocks.Exec(ctx, "DELETE FROM {t} WHERE user_id = ? OR blocked = ?", userID, userID)
	return errors.Join(err, last, blocks)
}

// clean [Private]: removes spaces around the text and letters that databases refuse, and checks its length.
func clean(name string, text *string, size int, required bool) error {
	var err error
	if *text, err = kit.Text(*text, size); err != nil {
		return &Error{http.StatusBadRequest, name + ": " + err.Error()}
	}
	if required && *text == "" {
		return &Error{http.StatusBadRequest, name + " is required"}
	}
	return nil
}

// answer [Private]: writes the value, or the error.
func (m *Module) answer(c *gin.Context, value any, err error) {
	c.Header("Cache-Control", "no-store")
	var refused *Error
	switch {
	case errors.As(err, &refused):
		c.JSON(refused.Status, gin.H{"error": refused.Message})
	case err != nil:
		m.config.Logger.Error("comment-api: "+c.Request.Method+" "+c.FullPath(), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "something went wrong, try again"})
	case value == nil:
		c.Status(http.StatusNoContent)
	default:
		c.JSON(http.StatusOK, value)
	}
}

// body [Private]: reads the JSON body, or answers 400.
func body(c *gin.Context, into any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	if err := c.ShouldBindJSON(into); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
		return false
	}
	return true
}

// handleList [Route]: GET /api/comments?topic=post:hello&before=
func (m *Module) handleList(c *gin.Context) {
	user, _ := m.config.Auth.CurrentUser(c)
	ctx, topic := c.Request.Context(), c.Query("topic")
	before, _ := strconv.ParseInt(c.Query("before"), 10, 64)
	comments, err := m.List(ctx, topic, user.ID, before, 30)
	if err != nil {
		m.answer(c, nil, err)
		return
	}
	stars, err := m.Stars(ctx, topic)
	// "mine" lets the page show a delete button.
	mine := []string{}
	for _, comment := range comments {
		for _, c := range append([]Comment{comment}, comment.Answers...) {
			if user.ID != "" && c.UserID == user.ID {
				mine = append(mine, c.ID)
			}
		}
	}
	blocked := 0
	if user.ID != "" && err == nil {
		var list []block
		list, err = m.blocks.Find(ctx, "WHERE user_id = ?", user.ID)
		blocked = len(list)
	}
	m.answer(c, gin.H{"blocked": blocked, "report": m.config.OnReport != nil, "items": comments, "stars": stars, "mine": mine, "signed_in": user.ID != "", "own": user.ID != "" && m.config.Owns != nil && m.config.Owns(ctx, user.ID, topic)}, err)
}

// handleAdd [Route]: POST /api/comments
func (m *Module) handleAdd(c *gin.Context) {
	var in struct {
		Topic, Text, Parent string
		Stars               int64
	}
	user, ok := m.config.Auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"authenticated": false})
		return
	}
	if body(c, &in) {
		if in.Parent != "" {
			comment, err := m.Answer(c.Request.Context(), user, in.Parent, in.Text)
			m.answer(c, comment, err)
			return
		}
		comment, err := m.Add(c.Request.Context(), user, in.Topic, in.Text, in.Stars)
		m.answer(c, comment, err)
	}
}

// handleDelete [Route]: DELETE /api/comments/:id
func (m *Module) handleDelete(c *gin.Context) {
	user, ok := m.config.Auth.CurrentUser(c)
	if !ok || user.ID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"authenticated": false})
		return
	}
	m.answer(c, nil, m.Delete(c.Request.Context(), c.Param("id"), user.ID))
}

// handleAll [Route]: GET /api/comments/admin?all=1&before=
func (m *Module) handleAll(c *gin.Context) {
	if c.Query("all") == "1" {
		before, _ := strconv.ParseInt(c.Query("before"), 10, 64)
		comments, err := m.All(c.Request.Context(), before)
		m.answer(c, comments, err)
		return
	}
	comments, err := m.Waiting(c.Request.Context())
	m.answer(c, comments, err)
}

// handleChange [Route]: PUT /api/comments/admin/:id
func (m *Module) handleChange(c *gin.Context) {
	var in struct {
		Approved bool
		Reply    string
	}
	if body(c, &in) {
		comment, err := m.Change(c.Request.Context(), c.Param("id"), in.Approved, in.Reply)
		m.answer(c, comment, err)
	}
}

// handleRemove [Route]: DELETE /api/comments/admin/:id
func (m *Module) handleRemove(c *gin.Context) {
	m.answer(c, nil, m.Delete(c.Request.Context(), c.Param("id"), ""))
}
