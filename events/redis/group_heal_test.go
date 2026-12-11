package redis

// EVT-6 regression tests. The consumer created its group once, ignored the
// error, and only ever retried the read, so a group that was never created
// (Redis unreachable at start) or was lost with its stream (deleted, flushed,
// failover) left the consumer answering NOGROUP for the life of the process.

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// TestGroupHeal_CreationFailedAtStart: the first EnsureGroup fails, as it does
// when Redis is not up yet; the consumer must still end up consuming.
func TestGroupHeal_CreationFailedAtStart(t *testing.T) {
	ops := newStreamFake()
	ops.requireGroups = true
	ops.ensureErrs = []error{errors.New("dial tcp 127.0.0.1:6379: connection refused")}
	ops.push("test:invoice.created", msg("1-1", "invoice.created"))
	b := fakeBus(ops)

	sub, delivered := recordingSub("invoice.created")
	mustSubscribe(t, b, sub)

	eventually(t, "the event delivered once the group was recreated",
		func() bool { return delivered("ev-1-1") == 1 })
}

// TestGroupHeal_GroupLostWhileRunning: the group disappears under a running
// consumer, as it does when its stream is deleted or Redis fails over.
func TestGroupHeal_GroupLostWhileRunning(t *testing.T) {
	ops := newStreamFake()
	ops.requireGroups = true
	b := fakeBus(ops)

	sub, delivered := recordingSub("invoice.created")
	mustSubscribe(t, b, sub)
	eventually(t, "the group created at start", func() bool { return ops.ensures() == 1 })

	ops.dropGroup("test:invoice.created", "default")
	ops.push("test:invoice.created", msg("2-1", "invoice.created"))

	eventually(t, "the event delivered after the group was recreated",
		func() bool { return delivered("ev-2-1") == 1 })
}

// TestGroupHeal_FailedCreationAtStartIsWarned: a group that cannot be created
// when the consumer starts is reported, not discarded.
func TestGroupHeal_FailedCreationAtStartIsWarned(t *testing.T) {
	logs := captureLogs(t)
	ops := newStreamFake()
	ops.requireGroups = true
	ops.ensureErrs = []error{errors.New("connection refused")}
	b := fakeBus(ops)

	mustSubscribe(t, b, patterns("invoice.created"))
	eventually(t, "the group recreated", func() bool { return ops.ensures() >= 2 })

	if len(logs.find(slog.LevelWarn, "could not be created")) != 1 {
		t.Errorf("the failed creation at start was not logged at WARN")
	}
}

// TestGroupHeal_HealedReadIsNotWarned: a NOGROUP that heals on the first try
// is reported at INFO, not logged as a failed read and not made to wait out a
// backoff.
func TestGroupHeal_HealedReadIsNotWarned(t *testing.T) {
	logs := captureLogs(t)
	ops := newStreamFake()
	ops.requireGroups = true
	b := fakeBus(ops)

	sub, delivered := recordingSub("invoice.created")
	mustSubscribe(t, b, sub)
	eventually(t, "the group created at start", func() bool { return ops.ensures() == 1 })
	ops.dropGroup("test:invoice.created", "default")
	ops.push("test:invoice.created", msg("1-1", "invoice.created"))
	eventually(t, "the event delivered", func() bool { return delivered("ev-1-1") == 1 })

	if len(logs.find(slog.LevelInfo, "recreated")) != 1 {
		t.Errorf("the recreation was not logged at INFO")
	}
	if got := logs.find(slog.LevelWarn, "read failed"); len(got) != 0 {
		t.Errorf("a healed NOGROUP was logged as a failed read: %v", got[0].attrs)
	}
}

// TestGroupHeal_FailedRecreationIsReported: when recreating fails too, the
// read failure is logged with both errors, so a missing permission is visible.
func TestGroupHeal_FailedRecreationIsReported(t *testing.T) {
	logs := captureLogs(t)
	ops := newStreamFake()
	ops.requireGroups = true
	noperm := errors.New("NOPERM this user has no permissions to run the 'xgroup' command")
	ops.ensureErrs = []error{noperm, noperm}
	b := fakeBus(ops)

	mustSubscribe(t, b, patterns("invoice.created"))

	eventually(t, "a WARN for the failed read", func() bool {
		return len(logs.find(slog.LevelWarn, "read failed")) > 0
	})
	got, _ := logs.find(slog.LevelWarn, "read failed")[0].attrs["error"].(string)
	for _, want := range []string{"NOGROUP", "NOPERM"} {
		if !strings.Contains(got, want) {
			t.Errorf("read failure %q does not carry %s", got, want)
		}
	}
}
