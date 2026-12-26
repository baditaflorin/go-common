package backoffcoord

import (
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/baditaflorin/go-common/response"
)

const maxDecisionBytes = 16 << 10

// DecodeWait reads a successful fleet decision envelope and returns its
// wait_ms, capped at maxWait (the default cap applies when maxWait <= 0).
// For standalone coordinators using the legacy flat response, accept an
// explicit top-level wait_ms only if no envelope fields are present.
// A missing, null, negative or malformed wait is an error; zero explicitly
// means no wait. No error includes the response body.
func DecodeWait(r io.Reader, maxWait time.Duration) (time.Duration, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxDecisionBytes+1))
	if err != nil || len(body) > maxDecisionBytes {
		return 0, errors.New("backoffcoord: unreadable or oversized decision")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return 0, errors.New("backoffcoord: invalid decision JSON")
	}
	var dec struct {
		WaitMS *int64 `json:"wait_ms"`
	}
	_, hasStatus := fields["status"]
	_, hasData := fields["data"]
	_, hasError := fields["error"]
	if hasStatus || hasData || hasError {
		var status string
		if err := json.Unmarshal(fields["status"], &status); err != nil || status != "success" {
			return 0, errors.New("backoffcoord: unsuccessful decision envelope")
		}
		if err := response.DecodeDataBytes(body, &dec); err != nil {
			return 0, errors.New("backoffcoord: invalid decision envelope")
		}
	} else if err := json.Unmarshal(body, &dec); err != nil {
		return 0, errors.New("backoffcoord: invalid flat decision")
	}
	if dec.WaitMS == nil || *dec.WaitMS < 0 {
		return 0, errors.New("backoffcoord: missing or invalid wait_ms")
	}
	if maxWait <= 0 {
		maxWait = defaultMaxWait
	}
	// Cap before converting milliseconds to avoid overflowing time.Duration
	// if a coordinator returns a very large value.
	if *dec.WaitMS > maxWait.Milliseconds() {
		return maxWait, nil
	}
	return time.Duration(*dec.WaitMS) * time.Millisecond, nil
}
