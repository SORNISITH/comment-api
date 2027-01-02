# comment-api: Comments and reviews

**[Example](https://sornisith.github.io/example/comment-api)**

Users write comments and star reviews for a blog post, a product or anything else. The owner checks them first and can answer. Works with SQLite, PostgreSQL and MySQL.

## Configuration

```go
comments := commentapi.New(commentapi.Config{Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect), Admin: perms.Require("comments", "manage")})
err := comments.Init()
```

### Config

| Field | Type | Default |
| --- | --- | --- |
| `DB` | `*sql.DB` | required |
| `Router` | `gin.IRouter` | none = no routes |
| `Auth` | `authapi.Authenticator` | required with `Router` |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `Table` | `string` | `"nz_comments"` |
| `Prefix` | `string` | `"/api/comments"` |
| `Open` | `bool` | `false`: visible after the check |
| `MaxLength` | `int` | `2000` letters |
| `MaxPerHour` | `int` | `10` for each user |
| `Name` | `func(ctx, user authapi.User) (string, error)` | the username, never the email |
| `Check` | `func(ctx, user authapi.User, c *Comment) error` | none; the error is shown to the user |
| `OnNew` | `func(ctx, c Comment)` | none |
| `OnReport` | `func(ctx, user, c Comment, reason string) error` | none = no "Report" |
| `Owns` | `func(ctx, userID, topic string) bool` | none; `true` for the own page of the user: the list has `"own": true`, `comment-ui` shows no form |
| `Admin` | `gin.HandlerFunc` | none = no admin routes |
| `UI` | `commentapi.Frontend` | none = no pages; `commentui.New(commentui.Config{})` |
| `Logger` | `*slog.Logger` | `slog.Default()` |

## Custom

```go
commentapi.Config{Check: func(ctx context.Context, user authapi.User, c *commentapi.Comment) error {
	if c.Stars > 0 && !hasBought(ctx, user.ID, c.Topic) {
		return errors.New("only buyers write reviews")
	}
	return nil // also check that the topic exists
}}
```

## API

- `commentapi.New(config Config) *Module`, `(m *Module) Init() error`
- `Add(ctx, user, topic, text, stars) (Comment, error)`: stars `0` = a comment
- `Answer(ctx, user, commentID, text) (Comment, error)`: from user to user; `Comment.Answers` has them, oldest first
- `List(ctx, topic, userID, before, limit) ([]Comment, error)`, `Stars(ctx, topic) (Summary, error)`
- `Waiting(ctx) ([]Comment, error)`, `Change(ctx, id, approved, reply) (Comment, error)`, `Delete(ctx, id, userID) error`, `DeleteUser(ctx, userID) error`

## Endpoints

| Method | Path | Returns |
| --- | --- | --- |
| `GET` | `/api/comments?topic=post:hello&before=` | `{"items": [], "stars": {"count": 2, "average": 4.5}, "mine": [], "signed_in": true}` |
| `POST` | `/api/comments` `{"topic": "", "text": "", "stars": 5}` | comment; `409` second review; `429` too many |
| `POST` | `/api/comments` `{"parent": "COMMENT_ID", "text": ""}` | answer to a comment |
| `DELETE` | `/api/comments/:id` | `204`, with its answers |
| `POST` | `/api/comments/:id/block` | `204`: this person does not see the comments of the writer any more |
| `DELETE` | `/api/comments/blocks` | `204`: sees them again |
| `POST` | `/api/comments/:id/report` `{"reason": ""}` | `204`; only with `OnReport` |
| `GET` | `/api/comments/admin` | comments to check |
| `GET` | `/api/comments/admin?all=1&before=` | 100 comments of all topics, newest first |
| `PUT` `DELETE` | `/api/comments/admin/:id` `{"approved": true, "reply": ""}` | comment / `204` |

## Limits

- Show `text`, `name` and `reply` as text, not as HTML.
- Without `Check` a user can write to any topic.
- One review for each user and topic, comments without stars are not limited to one.
- Answers have one level: an answer to an answer goes under the same comment.
