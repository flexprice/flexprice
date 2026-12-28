package scenarios

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/scenario"
	"github.com/flexprice/go-sdk/v2/models/types"
)

// pulseStampKey is the persona's metadata entry every run overwrites.
const pulseStampKey = "e2eprobe_pulse_at"

// pulseWrite commits the smallest write the API has, one customer row, and
// reads it back: the first shows a stalled writer, the second a lagging replica.
type pulseWrite struct {
	callTimeout time.Duration
	visible     pollWindow
}

func newPulseWrite(scenario.Deps) *pulseWrite {
	return &pulseWrite{callTimeout: pulseCallTimeout, visible: pollWindow{every: 2 * time.Second, within: 30 * time.Second}}
}

func (*pulseWrite) Name() string        { return "pulse-write" }
func (*pulseWrite) Kind() e2eprobe.Kind { return e2eprobe.KindPulse }
func (*pulseWrite) Requires() []e2eprobe.Trait {
	return []e2eprobe.Trait{e2eprobe.TraitSubscription}
}

func (s *pulseWrite) Run(ctx context.Context, sc *scenario.Context) e2eprobe.Result {
	current, err := s.customer(ctx, sc)
	if err != nil {
		return sc.Fail("customer_read", err)
	}
	sc.Attr("customer_id", *current.ID)

	// The API replaces the whole map, so the tags that mark the persona go back with the stamp.
	stamp := sc.Now().UTC().Format(time.RFC3339Nano)
	metadata := map[string]string{}
	maps.Copy(metadata, current.Metadata)
	metadata[pulseStampKey] = stamp
	err = callWithin(ctx, s.callTimeout, func(ctx context.Context) error {
		_, err := sc.Client().Customers().Update(ctx, types.UpdateCustomerRequest{Metadata: metadata}, current.ID, nil)
		return err
	})
	if err != nil {
		return sc.Fail("customer_write", err)
	}

	err = s.visible.until(ctx, func(ctx context.Context) error {
		read, err := s.customer(ctx, sc)
		if err != nil {
			return err
		}
		if got := read.Metadata[pulseStampKey]; got != stamp {
			return fmt.Errorf("a committed customer update is not readable: want %s %s, got %q", pulseStampKey, stamp, got)
		}
		return nil
	})
	if err != nil {
		return sc.Fail("read_back", err)
	}
	return sc.Result("pulse_write")
}

func (s *pulseWrite) customer(ctx context.Context, sc *scenario.Context) (*types.CustomerResponse, error) {
	var customer *types.CustomerResponse
	err := callWithin(ctx, s.callTimeout, func(ctx context.Context) error {
		resp, err := sc.Client().Customers().GetByExternalID(ctx, sc.Persona().ExternalID())
		if err != nil {
			return err
		}
		if resp == nil || resp.CustomerResponse == nil || resp.CustomerResponse.ID == nil {
			return errors.New("empty customer response")
		}
		customer = resp.CustomerResponse
		return nil
	})
	return customer, err
}
