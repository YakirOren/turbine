package dashboard

import (
	"context"
	"strconv"
)

var ctxBG = context.Background()

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
