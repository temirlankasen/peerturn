package daemon

import (
	"sync/atomic"
	"time"
)

// clockFrozen pins the daemon clock to one second in tests that cross
// lifetimes of days, such as an invitation followed by two message
// lifetimes; time moves only when such a test sets it, so checks one second
// before a boundary cannot drift past it. It is zero outside those tests,
// and they never run in parallel with others.
var clockFrozen atomic.Int64

func unixNow() int64 {
	if frozen := clockFrozen.Load(); frozen != 0 {
		return frozen
	}
	return time.Now().Unix()
}
