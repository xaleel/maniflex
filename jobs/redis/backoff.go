package redis

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/xaleel/maniflex/jobs"
)

// storableBackoff reduces p to a policy decodeBackoff can rebuild in another
// process: nil or one of the two in package jobs. Any other is refused, because
// the job would otherwise run with a retry schedule its author did not choose.
func storableBackoff(p jobs.BackoffPolicy) (jobs.BackoffPolicy, error) {
	switch b := p.(type) {
	case nil:
		return nil, nil
	case jobs.FixedBackoff, jobs.ExponentialBackoff:
		return p, nil
	case *jobs.FixedBackoff:
		if b == nil {
			return nil, nil
		}
		return *b, nil
	case *jobs.ExponentialBackoff:
		if b == nil {
			return nil, nil
		}
		return *b, nil
	}
	return nil, fmt.Errorf("jobs/redis: cannot store Job.Backoff of type %T; "+
		"use jobs.FixedBackoff or jobs.ExponentialBackoff", p)
}

// decodeBackoff reads the plain JSON of a policy storableBackoff allowed. The
// two are told apart by their fields. Anything else reads as nil, the default
// policy: a job retried on another schedule is better than a job lost.
func decodeBackoff(raw []byte) jobs.BackoffPolicy {
	var f struct{ Delay, Base, Max *time.Duration }
	if len(raw) == 0 || json.Unmarshal(raw, &f) != nil {
		return nil
	}
	switch {
	case f.Delay != nil:
		return jobs.FixedBackoff{Delay: *f.Delay}
	case f.Base != nil && f.Max != nil:
		return jobs.ExponentialBackoff{Base: *f.Base, Max: *f.Max}
	}
	return nil
}
