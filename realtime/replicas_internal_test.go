package realtime

import (
	"slices"
	"testing"
)

// Each replica's hub serves its own clients, so it must receive every event.
// It subscribed in the zero Group, and on a broker every replica's hub then
// joined group "default" and shared the events: each reached only the clients
// of the replica that happened to receive it. It also took the app's own
// default group, so whichever subscribed second was refused.
func TestNewHub_SubscribesWithBroadcast(t *testing.T) {
	bus := &synchronousTestBus{}
	h, err := NewHub(HubConfig{Bus: bus})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.cancel()

	if !bus.sub.Broadcast {
		t.Error("the hub's subscription is not Broadcast, so replicas would share the events")
	}
	if !slices.Equal(bus.sub.Patterns, []string{"*"}) {
		t.Errorf("the hub subscribed to %v, want every event", bus.sub.Patterns)
	}
}
