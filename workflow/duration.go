package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// A Duration is a length of time that appears in a workflow file as a string
// in the syntax of [time.ParseDuration], such as "45m" or "1h30m". In a
// workflow it is always greater than zero; a zero Duration means "not set" and
// is left out when a [Workflow] is marshalled.
type Duration time.Duration

// String returns the duration as time.Duration does, for example "45m0s".
func (d Duration) String() string { return time.Duration(d).String() }

// MarshalJSON writes the duration as a string that UnmarshalJSON reads back
// exactly.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// UnmarshalJSON reads a string in the syntax of [time.ParseDuration] and
// refuses a duration that is zero or negative, or a value that is not a
// string. A JSON null leaves the Duration as it was.
func (d *Duration) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf(`workflow: a duration must be a JSON string such as "45m": %w`, err)
	}
	v, err := parseDuration(s)
	if err != nil {
		return fmt.Errorf("workflow: duration %q %w", s, err)
	}
	*d = v
	return nil
}

// Why a string is not a usable duration. They read after the quoted text:
// `"abc" is not a duration ...`.
var (
	errNotDuration = errors.New(`is not a duration (use Go syntax such as "45m" or "1h30m")`)
	errNotPositive = errors.New("must be greater than zero")
)

// parseDuration reads s as a duration greater than zero.
func parseDuration(s string) (Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, errNotDuration
	}
	if d <= 0 {
		return 0, errNotPositive
	}
	return Duration(d), nil
}
