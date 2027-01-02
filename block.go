package commentapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// block [Private]: a user does not see the comments of another one.
type block struct {
	ID        string `db:"id,key,size=64"`
	UserID    string `db:"user_id,size=191,index"`
	Blocked   string `db:"blocked,size=191,index"`
	CreatedAt int64  `db:"created_at"`
}

// find [Private]: reads a comment that everybody can see.
func (m *Module) find(ctx context.Context, id string) (Comment, error) {
	found, err := m.table.Find(ctx, "WHERE id = ? AND approved = ?", id, true)
	if err == nil && len(found) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return Comment{}, err
	}
	return found[0], nil
}

// Block [Public]: hides all comments of the writer of this comment from a user.
func (m *Module) Block(ctx context.Context, userID, commentID string) error {
	c, err := m.find(ctx, commentID)
	if err != nil {
		return err
	}
	if c.UserID == userID {
		return &Error{http.StatusBadRequest, "this is your own comment"}
	}
	sum := sha256.Sum256([]byte(userID + "\x00" + c.UserID))
	id := hex.EncodeToString(sum[:])
	if old, err := m.blocks.Find(ctx, "WHERE id = ?", id); err != nil || len(old) > 0 {
		return err
	}
	return m.blocks.Insert(ctx, block{id, userID, c.UserID, time.Now().UnixMilli()})
}

// Unblock [Public]: shows the comments of all blocked people again.
func (m *Module) Unblock(ctx context.Context, userID string) error {
	_, err := m.blocks.Exec(ctx, "DELETE FROM {t} WHERE user_id = ?", userID)
	return err
}

// handleBlock [Route]: POST /api/comments/:id/block
func (m *Module) handleBlock(c *gin.Context) {
	user, _ := m.config.Auth.CurrentUser(c)
	m.answer(c, nil, m.Block(c.Request.Context(), user.ID, c.Param("id")))
}

// handleUnblock [Route]: DELETE /api/comments/blocks
func (m *Module) handleUnblock(c *gin.Context) {
	user, _ := m.config.Auth.CurrentUser(c)
	m.answer(c, nil, m.Unblock(c.Request.Context(), user.ID))
}

// handleReport [Route]: POST /api/comments/:id/report {"reason": "spam"}
func (m *Module) handleReport(c *gin.Context) {
	var in struct{ Reason string }
	if !body(c, &in) {
		return
	}
	user, _ := m.config.Auth.CurrentUser(c)
	comment, err := m.find(c.Request.Context(), c.Param("id"))
	if err == nil {
		err = clean("reason", &in.Reason, 500, true)
	}
	if err == nil {
		err = m.config.OnReport(c.Request.Context(), user, comment, in.Reason)
	}
	m.answer(c, nil, err)
}
