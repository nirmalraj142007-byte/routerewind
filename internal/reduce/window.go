package reduce

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// ErrNoDump is returned (wrapped) by Window when no table dump can start the
// window.
var ErrNoDump = errors.New("reduce: no table dump in the window")

// Window implements the alignment rule (R11) for the window [from, to). The
// window starts at initDump, the first table dump at or after from. The update
// files to apply are those whose start time is in [initDump, to), in time
// order. Within them apply only the records InWindow accepts; records stamped
// exactly at initDump collapse with the baseline by the same-second rule.
func Window(from, to time.Time, ribTimes, updateFileTimes []time.Time) (initDump time.Time, files []time.Time, err error) {
	if !from.Before(to) {
		return time.Time{}, nil, fmt.Errorf("reduce: empty window: from %s, to %s", from.Format(time.RFC3339), to.Format(time.RFC3339))
	}
	found := false
	for _, t := range ribTimes {
		if !t.Before(from) && t.Before(to) && (!found || t.Before(initDump)) {
			initDump, found = t, true
		}
	}
	if !found {
		return time.Time{}, nil, fmt.Errorf("%w: from %s, to %s", ErrNoDump, from.Format(time.RFC3339), to.Format(time.RFC3339))
	}
	for _, t := range updateFileTimes {
		if !t.Before(initDump) && t.Before(to) {
			files = append(files, t)
		}
	}
	slices.SortFunc(files, time.Time.Compare)
	return initDump, files, nil
}

// InWindow reports whether a record stamped t belongs to the window that
// starts at initDump and stops at to: initDump <= t < to.
func InWindow(t uint32, initDump, to time.Time) bool {
	return int64(t) >= initDump.Unix() && int64(t) < to.Unix()
}
