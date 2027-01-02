package store

// RecoveryEstimate says when a used-up window is expected to have quota
// again, from the reset times known and without any new use. It is an
// estimate made with the notification, and no sign that quota came back.
type RecoveryEstimate struct {
	// Steps are the expected recoveries, earliest first, one for each time;
	// empty, never nil, when none is known.
	Steps []RecoveryStep `json:"steps"`
	// Incomplete is set when Steps does not tell of every account: the time
	// of one is not known, or there are more steps than are kept.
	Incomplete bool `json:"incomplete"`
	// OtherWindows is what is left of the other windows of the same quota
	// group, as far as a reading tells.
	OtherWindows []WindowRemaining `json:"other_windows,omitempty"`
}

// RecoveryStep is one expected recovery.
type RecoveryStep struct {
	// At is in RFC 3339, with the offset of the configured time zone.
	At string `json:"at"`
	// RemainingPercent is what the window is expected to have from At on,
	// the earlier steps included.
	RemainingPercent float64 `json:"remaining_percent"`
}

// WindowRemaining is what is left of a window, named 5h, 7d or by its
// length.
type WindowRemaining struct {
	Window           string  `json:"window"`
	RemainingPercent float64 `json:"remaining_percent"`
}
