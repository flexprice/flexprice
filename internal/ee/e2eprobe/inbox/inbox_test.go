package inbox

import (
	"context"
	"testing"
	"time"
)

func ev(at time.Time, typ, customer string) Event {
	return Event{ReceivedAt: at, EventType: typ, CustomerID: customer, EntityID: customer}
}

func TestInbox_EvictsBeyondCapacity(t *testing.T) {
	in := New(Options{Capacity: 3})
	at := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		in.Record(ev(at.Add(time.Duration(i)*time.Second), "customer.created", "c"))
	}
	st := in.Stats()
	if st.Total != 3 || st.ByType["customer.created"] != 3 || !st.OldestAt.Equal(at.Add(2*time.Second)) || !st.LastReceivedAt.Equal(at.Add(4*time.Second)) {
		t.Errorf("stats = %+v", st)
	}
}

func TestInbox_EvictsBeyondRetention(t *testing.T) {
	in := New(Options{Capacity: 10, Retention: time.Hour})
	at := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	in.Record(ev(at, "customer.created", "old"))
	in.Record(ev(at.Add(2*time.Hour), "customer.created", "new"))
	if got := in.Find(Match{}); len(got) != 1 || got[0].CustomerID != "new" {
		t.Errorf("retention eviction failed: %+v", got)
	}
}

func TestAwait_ReturnsLaterMatch(t *testing.T) {
	in := New(Options{})
	go func() {
		time.Sleep(50 * time.Millisecond)
		in.Record(ev(time.Now(), "customer.created", "c1"))
		in.Record(ev(time.Now(), "customer.created", "c2"))
	}()
	got, err := in.Await(context.Background(), Match{CustomerID: "c2"}, 2*time.Second)
	if err != nil || got.CustomerID != "c2" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestInbox_RemembersWhenAWebhookWasFirstDue(t *testing.T) {
	box := New(Options{})
	if !box.FirstDue().IsZero() {
		t.Fatal("nothing is due on a fresh inbox")
	}
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	box.NoteDue(at)
	box.NoteDue(at.Add(time.Hour))
	box.NoteDue(at.Add(-time.Hour))
	if !box.FirstDue().Equal(at.Add(-time.Hour)) {
		t.Fatalf("silence is measured from the first webhook owed, got %s", box.FirstDue())
	}
}
