package e2eprobe

import (
	"testing"
)

func TestMeters_KeysUniqueAndLookupKeysMatchLegacy(t *testing.T) {
	meters := Meters()
	if len(meters) != 14 {
		t.Fatalf("expected 14 meters, got %d", len(meters))
	}
	seen := map[string]bool{}
	for _, m := range meters {
		if seen[m.Key] {
			t.Errorf("duplicate key %q", m.Key)
		}
		seen[m.Key] = true
		if m.LookupKey != "e2eprobe_"+m.Key+"_feature" {
			t.Errorf("%s: lookup key %q breaks the legacy naming the tenant already carries", m.Key, m.LookupKey)
		}
		if m.EventName != "e2eprobe_"+m.Key {
			t.Errorf("%s: event name %q", m.Key, m.EventName)
		}
		if _, ok := MeterByKey(m.Key); !ok {
			t.Errorf("MeterByKey(%q) missing", m.Key)
		}
		if got, ok := MeterByEventName(m.EventName); !ok || got.Key != m.Key {
			t.Errorf("MeterByEventName(%q) = %+v", m.EventName, got)
		}
	}
	if _, ok := MeterByKey("nope"); ok {
		t.Error("unknown key must not resolve")
	}
}
