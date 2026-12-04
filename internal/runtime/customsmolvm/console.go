package customsmolvm

import (
	"context"
	"net/url"
	"strconv"

	rt "sandbox-platform/internal/runtime"
)

func (a *Adapter) ReadConsole(ctx context.Context, name, incarnation string, after uint64) (rt.ConsolePage, error) {
	query := url.Values{"incarnation": {incarnation}, "after": {strconv.FormatUint(after, 10)}}
	var page rt.ConsolePage
	_, err := a.read(ctx, "/api/v1/runtime-ext/v1/machines/"+url.PathEscape(name)+"/console?"+query.Encode(), &page)
	return page, err
}
