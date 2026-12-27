// Package jobsx bridges a scheduled.Runner to the jobs system, enabling the
// durable/distributed sweep path without making the core scheduled package
// depend on jobs.
//
// Wire one sweep per interval through jobs/cron. Each job is taken by exactly one
// worker, however many replicas there are; but a cron.Scheduler running on every
// replica enqueues a job on each, so run it on one, or give it a cron.Locker as
// here:
//
//	runner, _ := scheduled.New(server, cfg)
//	sched := cron.New(queue, logger, cron.WithLocker(locker))
//	sched.Add(cron.Entry{Every: time.Minute, Job: jobs.Job{Type: "maniflex.scheduled.sweep"}})
//	worker, _ := jobs.NewWorker(jobs.WorkerConfig{
//		Source:   queue,
//		Handlers: map[string]jobs.Handler{jobsx.JobType: jobsx.JobHandler(runner)},
//	})
package jobsx

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/xaleel/maniflex/jobs"
	"github.com/xaleel/maniflex/scheduled"
)

// JobType is the conventional jobs.Job.Type for a scheduled sweep.
const JobType = "maniflex.scheduled.sweep"

// JobHandler returns a jobs.Handler that runs exactly one sweep. The Report is
// JSON-encoded into the Result's Output. If any model or row failed, the handler
// returns those errors, so the job is retried; what did succeed stays done, and a
// repeated sweep does not act on it again.
func JobHandler(r *scheduled.Runner) jobs.Handler {
	return func(ctx context.Context, _ jobs.Job) (jobs.Result, error) {
		rep, err := r.Sweep(ctx)
		if err != nil {
			return jobs.Result{}, err
		}
		out, err := json.Marshal(toReportJSON(rep))
		if err != nil {
			return jobs.Result{}, err
		}
		return jobs.Result{Output: out}, errors.Join(rep.Errors...)
	}
}

// reportJSON is a JSON-friendly projection of scheduled.Report (Report.Errors
// holds error values, which do not marshal usefully).
type reportJSON struct {
	Deleted   int                             `json:"deleted"`
	Updated   int                             `json:"updated"`
	Skipped   int                             `json:"skipped"`
	Truncated bool                            `json:"truncated"`
	PerModel  map[string]scheduled.ModelCount `json:"per_model"`
	Errors    []string                        `json:"errors,omitempty"`
}

func toReportJSON(r scheduled.Report) reportJSON {
	rj := reportJSON{
		Deleted: r.Deleted, Updated: r.Updated, Skipped: r.Skipped, Truncated: r.Truncated,
		PerModel: r.PerModel,
	}
	for _, e := range r.Errors {
		rj.Errors = append(rj.Errors, e.Error())
	}
	return rj
}
