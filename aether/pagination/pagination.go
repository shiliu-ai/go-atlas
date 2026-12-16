package pagination

import "github.com/gin-gonic/gin"

const (
	DefaultPage = 1
	DefaultSize = 20
	MaxSize     = 100
)

// Request represents pagination parameters from the client.
type Request struct {
	Page int `form:"page" json:"page"`
	Size int `form:"size" json:"size"`
}

// Normalize ensures page and size are within valid bounds.
func (r *Request) Normalize() {
	if r.Page < 1 {
		r.Page = DefaultPage
	}
	if r.Size < 1 {
		r.Size = DefaultSize
	}
	if r.Size > MaxSize {
		r.Size = MaxSize
	}
}

// Offset returns the SQL-style offset for the current page.
func (r *Request) Offset() int {
	return (r.Page - 1) * r.Size
}

// Response is a type-safe paginated result envelope.
// Nil slices are normalized to an empty slice by NewResponse so JSON always
// serializes "list": [] rather than null.
type Response[T any] struct {
	List  []T   `json:"list"`
	Total int64 `json:"total"`
	Page  int   `json:"page"`
	Size  int   `json:"size"`
}

// NewResponse creates a paginated response for list. A nil list is normalized
// to a non-nil empty slice so JSON clients always receive an array.
func NewResponse[T any](list []T, total int64, req Request) *Response[T] {
	if list == nil {
		list = make([]T, 0)
	}
	return &Response[T]{
		List:  list,
		Total: total,
		Page:  req.Page,
		Size:  req.Size,
	}
}

// FromContext extracts and normalizes pagination parameters from gin.Context.
func FromContext(c *gin.Context) Request {
	var req Request
	if c != nil {
		_ = c.ShouldBindQuery(&req)
	}
	req.Normalize()
	return req
}
