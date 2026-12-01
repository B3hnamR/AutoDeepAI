package deepai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
)

// laneGuessAhead is how many steps lane probing guesses upward (upstream may raise the lane before shipping the client).
const laneGuessAhead = 6

// laneCandidates returns the lane probe sequence: compile-time default first, then guess newer lanes upward,
// and finally fall back to older lanes.
//
// The order must not be reversed: probing must start from the compile-time lane so a tolerant upstream does not pin the gateway to an old value.
func laneCandidates() []string {
	base, err := strconv.Atoi(LaneVersion)
	if err != nil {
		return []string{LaneVersion}
	}
	out := make([]string, 0, laneGuessAhead+base)
	for lane := base; lane <= base+laneGuessAhead; lane++ {
		out = append(out, strconv.Itoa(lane))
	}
	for lane := base - 1; lane >= 2; lane-- {
		out = append(out, strconv.Itoa(lane))
	}
	return out
}

// DetectLane probes the available lane version via /models.
//
// Since 2026-11-14 /models requires an Api-Key, so probing needs account credentials; a hit is written back to Client,
// subsequent requests then carry the new lane; if all candidates fail, the last error is returned.
func (c *Client) DetectLane(ctx context.Context, acct *Account) (string, error) {
	var lastErr error
	for _, lane := range laneCandidates() {
		ok, err := c.laneWorks(ctx, lane, acct)
		if ok {
			c.SetLane(lane)
			return lane, nil
		}
		if err != nil {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = errors.New("all candidate lanes rejected by upstream (426)")
	}
	return "", lastErr
}

// laneWorks requests /models once with a candidate lane (only 2xx passes).
func (c *Client) laneWorks(ctx context.Context, lane string, acct *Account) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.ModelURL(PathModels), nil)
	if err != nil {
		return false, err
	}
	c.commonHeaders(req, acct)
	req.Header.Set(HeaderLane, lane) // override with the value under test
	resp, err := c.do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode/100 == 2, nil
}
