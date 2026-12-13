package nats

// streamFor's choice of stream, against a JetStreamContext that answers its
// two lookups. That the list is filtered by subject, which no fake can show,
// is pinned by TestServer_SubjectHeldBySeveralOtherStreamsIsRefused.

import (
	"errors"
	"strings"
	"testing"

	natsclient "github.com/nats-io/nats.go"
)

// fakeLookup answers the lookup by subject and the list of streams holding
// it. Any other JetStreamContext call panics on the nil embedded interface.
type fakeLookup struct {
	natsclient.JetStreamContext
	bySubject string
	byErr     error
	holding   []string
	listed    bool
}

func (f *fakeLookup) StreamNameBySubject(string, ...natsclient.JSOpt) (string, error) {
	return f.bySubject, f.byErr
}

func (f *fakeLookup) StreamNames(...natsclient.JSOpt) <-chan string {
	f.listed = true
	ch := make(chan string, len(f.holding))
	for _, name := range f.holding {
		ch <- name
	}
	close(ch)
	return ch
}

func streamForWith(f *fakeLookup, busStream string) (string, error) {
	return jetStreamOps{js: f, stream: busStream}.streamFor(">")
}

// One stream holding the subject is used whatever the Bus's stream is, and the
// list is not asked for.
func TestStreamFor_OneStreamHoldsTheSubject(t *testing.T) {
	f := &fakeLookup{bySubject: "events"}
	got, err := streamForWith(f, "MISSPELT")
	if err != nil || got != "events" {
		t.Fatalf("streamFor = %q, %v; want the stream the lookup found", got, err)
	}
	if f.listed {
		t.Error("listed the streams although the lookup found one")
	}
}

// A lookup that failed for another reason, such as JetStream not being
// enabled, is reported as it was.
func TestStreamFor_OtherLookupErrorsStand(t *testing.T) {
	f := &fakeLookup{byErr: natsclient.ErrJetStreamNotEnabled, holding: []string{"events"}}
	if _, err := streamForWith(f, "events"); !errors.Is(err, natsclient.ErrJetStreamNotEnabled) {
		t.Fatalf("err = %v, want ErrJetStreamNotEnabled", err)
	}
	if f.listed {
		t.Error("listed the streams after a lookup that did not refuse the subject")
	}
}

func TestStreamFor_SeveralHoldItIncludingTheBusStream(t *testing.T) {
	f := &fakeLookup{byErr: natsclient.ErrNoMatchingStream, holding: []string{"audit", "events", "billing"}}
	got, err := streamForWith(f, "events")
	if err != nil || got != "events" {
		t.Fatalf("streamFor = %q, %v; want the Bus's stream", got, err)
	}
}

func TestStreamFor_SeveralHoldItButNotTheBusStream(t *testing.T) {
	for _, busStream := range []string{"events", ""} {
		f := &fakeLookup{byErr: natsclient.ErrNoMatchingStream, holding: []string{"billing", "audit"}}
		got, err := streamForWith(f, busStream)
		if err == nil {
			t.Fatalf("bus stream %q: streamFor = %q, want an error", busStream, got)
		}
		if !errors.Is(err, natsclient.ErrNoMatchingStream) ||
			!strings.Contains(err.Error(), `streams audit, billing all hold subject ">"`) {
			t.Errorf("bus stream %q: error %q, want ErrNoMatchingStream naming audit and billing", busStream, err)
		}
	}
}

// No stream holding the subject, or a list that failed and so came back
// empty, leaves the lookup's error as it was.
func TestStreamFor_NoneHoldsIt(t *testing.T) {
	f := &fakeLookup{byErr: natsclient.ErrNoMatchingStream}
	if _, err := streamForWith(f, "events"); err != natsclient.ErrNoMatchingStream {
		t.Fatalf("err = %v, want ErrNoMatchingStream unwrapped", err)
	}
}

// A stream created between the lookup and the list is the one holding the
// subject.
func TestStreamFor_CreatedSinceTheLookup(t *testing.T) {
	f := &fakeLookup{byErr: natsclient.ErrNoMatchingStream, holding: []string{"late"}}
	got, err := streamForWith(f, "events")
	if err != nil || got != "late" {
		t.Fatalf("streamFor = %q, %v; want the one stream listed", got, err)
	}
}
