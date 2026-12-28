package sqlite

import (
	"time"
)

func instant(ns int64) time.Time { return time.Unix(0, ns).UTC() }
