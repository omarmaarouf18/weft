package handlers

import (
	"net/http"

	"github.com/omarmaarouf18/weft/kit/httpx"
)

// adminPage reads ?page= and ?limit= of an admin list: 20 items by default,
// at most 100. The kit bounds the page number, so page*limit cannot overflow
// and a page far past the end is an empty one.
func adminPage(r *http.Request) (page, limit int64) {
	p := httpx.PageFrom(r, 20, 100)
	return int64(p.Page), int64(p.Limit)
}
