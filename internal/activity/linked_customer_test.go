package activity

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// An alias entry names its customer from its own state: the snapshot of every alias write carries entity_type and
// entity_id, and no lookup is asked.
func TestLinkedCustomers_AliasFromState(t *testing.T) {
	fields, ok := RegistrationEntry(t, types.SystemEntityTypeAlias).Snapshot.state(&ent.Alias{
		ID: "alias_1", EntityID: "cust_1", EntityType: types.AliasEntityTypeCustomer, ValueNormalized: "acme",
	})
	require.True(t, ok)
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	var state map[string]any
	require.NoError(t, json.Unmarshal(raw, &state))

	// A lookup for aliases would fail the test: none should be asked.
	customers := LinkedCustomers{types.SystemEntityTypeAlias: fakeLookup{}}
	got, err := customers.customerID(context.Background(), types.SystemEntityTypeAlias, "alias_1", state)
	require.NoError(t, err)
	require.Equal(t, "cust_1", got)

	state["entity_type"] = "product"
	got, err = customers.customerID(context.Background(), types.SystemEntityTypeAlias, "alias_1", state)
	require.NoError(t, err)
	require.Empty(t, got, "an alias of another entity type has no customer")
}
