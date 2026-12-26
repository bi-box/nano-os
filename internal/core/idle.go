package core

import (
	"sync/atomic"
	"time"
)

var lastActivity atomic.Int64

func TouchActivity() { lastActivity.Store(time.Now().UnixNano()) }

func LastActivity() int64 { return lastActivity.Load() }
