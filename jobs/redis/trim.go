package redis

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

const (
	trimInterval = 10 * time.Second
	trimBatch    = 1000
)

// applyMaxLen trims the stream if Options.MaxLen asks for it and it is due. A
// failure is logged: it must not keep jobs from running.
func (q *Queue) applyMaxLen(ctx context.Context) {
	if q.maxLen <= 0 {
		return
	}
	now := time.Now()
	q.trimMu.Lock()
	due := !now.Before(q.nextTrim)
	if due {
		q.nextTrim = now.Add(trimInterval)
	}
	q.trimMu.Unlock()
	if !due {
		return
	}
	if err := q.trim(ctx); err != nil {
		slog.Default().Warn("jobs/redis: trimming the stream failed",
			slog.String("stream", q.stream), slog.String("error", err.Error()))
	}
}

// trim removes the oldest entries until maxLen are left or the next one is still
// needed. XADD's own MAXLEN would not do: it deletes the oldest entries whether or
// not their job has run.
func (q *Queue) trim(ctx context.Context) error {
	needed, err := q.oldestNeeded(ctx)
	if err != nil || needed == "" {
		return err
	}
	for {
		n, err := q.client.XLen(ctx, q.stream).Result()
		if err != nil {
			return err
		}
		excess := min(n-q.maxLen, trimBatch)
		if excess <= 0 {
			return nil
		}
		// The last of these is the first entry to keep.
		head, err := q.client.XRangeN(ctx, q.stream, "-", "+", excess+1).Result()
		if err != nil {
			return err
		}
		if int64(len(head)) <= excess {
			return nil // another worker trimmed in between
		}
		keep := head[excess].ID
		if idLess(needed, keep) {
			keep = needed
		}
		removed, err := q.client.XTrimMinID(ctx, q.stream, keep).Result()
		if err != nil {
			return err
		}
		if removed == 0 || keep == needed {
			return nil
		}
	}
}

// oldestNeeded returns the id below which every group has finished every entry:
// each group still needs what is pending in it and what it has not read. It
// returns "" when the stream has no group, since then nothing has been read.
func (q *Queue) oldestNeeded(ctx context.Context) (string, error) {
	groups, err := q.client.XInfoGroups(ctx, q.stream).Result()
	if err != nil {
		return "", fmt.Errorf("list groups: %w", err)
	}
	oldest := ""
	for _, g := range groups {
		id := g.LastDeliveredID
		if g.Pending > 0 {
			p, err := q.client.XPending(ctx, q.stream, g.Name).Result()
			if err != nil {
				return "", fmt.Errorf("pending of group %s: %w", g.Name, err)
			}
			if p.Count > 0 {
				id = p.Lower
			}
		}
		if oldest == "" || idLess(id, oldest) {
			oldest = id
		}
	}
	return oldest, nil
}

// idLess orders stream ids, which are "<milliseconds>-<sequence>".
func idLess(a, b string) bool {
	am, as := splitID(a)
	bm, bs := splitID(b)
	return am < bm || am == bm && as < bs
}

func splitID(id string) (ms, seq uint64) {
	m, s, _ := strings.Cut(id, "-")
	ms, _ = strconv.ParseUint(m, 10, 64)
	seq, _ = strconv.ParseUint(s, 10, 64)
	return ms, seq
}
